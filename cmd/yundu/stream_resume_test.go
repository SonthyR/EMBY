package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeDeterministicMedia(size int) []byte {
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte((i*31 + i/257) & 0xff)
	}
	return buf
}

// flakyRangeServer serves payload via HTTP Range, deliberately hijacking and
// abruptly closing the TCP connection after cutChunk bytes for the first
// maxDrops requests to simulate real-world mid-stream upstream unexpected EOF.
func newFlakyMediaServer(t *testing.T, payload []byte, cutChunk int, maxDrops int, etag string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(reqCount.Add(1))
		start := 0
		end := len(payload) - 1
		status := http.StatusOK

		if rawRange := strings.TrimSpace(r.Header.Get("Range")); rawRange != "" {
			if !strings.HasPrefix(rawRange, "bytes=") {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			parts := strings.SplitN(strings.TrimPrefix(rawRange, "bytes="), "-", 2)
			s, err := strconv.Atoi(parts[0])
			if err != nil || s < 0 || s >= len(payload) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			e := len(payload) - 1
			if len(parts) == 2 && parts[1] != "" {
				if parsedEnd, err2 := strconv.Atoi(parts[1]); err2 == nil && parsedEnd < e {
					e = parsedEnd
				}
			}
			if e < s {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			start, end = s, e
			status = http.StatusPartialContent
		}

		slice := payload[start : end+1]
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "bytes")
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		if status == http.StatusPartialContent {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(status)

		if n <= maxDrops && len(slice) > cutChunk {
			_, _ = w.Write(slice[:cutChunk])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			return
		}
		_, _ = w.Write(slice)
	}))
	t.Cleanup(srv.Close)
	return srv, &reqCount
}

func TestStreamResumeTransportHeals206And200Drops(t *testing.T) {
	payload := makeDeterministicMedia(256 << 10) // 256 KiB

	t.Run("206 Partial Content survives multiple abrupt TCP drops", func(t *testing.T) {
		srv, reqs := newFlakyMediaServer(t, payload, 40<<10, 3, `"v1-etag"`)
		tr := &streamResumeTransport{base: srv.Client().Transport, siteName: "Test206"}
		client := &http.Client{Transport: tr}

		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/emby/Videos/1/stream.mp4", nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=1024-%d", len(payload)-1))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do failed: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("expected 206, got %d", resp.StatusCode)
		}
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll failed despite auto-resume: %v", err)
		}
		want := payload[1024:]
		if !bytes.Equal(got, want) {
			t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(got), len(want))
		}
		if reqs.Load() != 4 {
			t.Fatalf("expected 4 upstream requests (1 initial + 3 resumes), got %d", reqs.Load())
		}
	})

	t.Run("200 OK with Accept-Ranges bytes resumes seamlessly", func(t *testing.T) {
		srv, reqs := newFlakyMediaServer(t, payload, 70<<10, 2, `"v2-etag"`)
		tr := &streamResumeTransport{base: srv.Client().Transport, siteName: "Test200"}
		client := &http.Client{Transport: tr}

		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/emby/Videos/2/stream.mkv", nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do failed: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll failed despite auto-resume: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(got), len(payload))
		}
		if reqs.Load() != 3 {
			t.Fatalf("expected 3 upstream requests (1 initial + 2 resumes), got %d", reqs.Load())
		}
	})
}

func TestStreamResumeRejectsCorruptedOrNon206Resume(t *testing.T) {
	spec := streamResumeSpec{
		rangeStart:  0,
		rangeEnd:    999,
		expectedLen: 1000,
		entityTotal: 1000,
		strongETag:  `"orig-etag"`,
		initialHost: "origin.example",
	}

	// Failing reader delivers 200 bytes then unexpected EOF.
	makeFailingInitial := func() io.ReadCloser {
		return &failingAfterReader{data: bytes.Repeat([]byte("A"), 200), err: io.ErrUnexpectedEOF}
	}

	makeFakeResp := func(status int, contentRange, etag, host string, body []byte) *http.Response {
		u, _ := url.Parse("https://" + host + "/video.mp4")
		h := make(http.Header)
		if contentRange != "" {
			h.Set("Content-Range", contentRange)
		}
		if etag != "" {
			h.Set("ETag", etag)
		}
		return &http.Response{
			StatusCode: status,
			Header:     h,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Request:    &http.Request{URL: u},
		}
	}

	cases := []struct {
		name string
		resp *http.Response
	}{
		{"returns 200 instead of 206", makeFakeResp(http.StatusOK, "", `"orig-etag"`, "origin.example", bytes.Repeat([]byte("B"), 1000))},
		{"wrong Content-Range start offset", makeFakeResp(http.StatusPartialContent, "bytes 0-999/1000", `"orig-etag"`, "origin.example", bytes.Repeat([]byte("B"), 1000))},
		{"mismatched entity total size", makeFakeResp(http.StatusPartialContent, "bytes 200-999/2048", `"orig-etag"`, "origin.example", bytes.Repeat([]byte("B"), 800))},
		{"changed strong ETag on same host", makeFakeResp(http.StatusPartialContent, "bytes 200-999/1000", `"different-etag"`, "origin.example", bytes.Repeat([]byte("B"), 800))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rb := newResumableStreamBody(
				context.Background(),
				makeFailingInitial(),
				spec,
				func(ctx context.Context, startOffset, endOffset int64) (*http.Response, error) {
					return tc.resp, nil
				},
				nil,
			)
			rb.backoffs = []time.Duration{0}
			defer rb.Close()

			got, err := io.ReadAll(rb)
			if err == nil {
				t.Fatalf("expected error on invalid resume response, got nil (len=%d)", len(got))
			}
			if len(got) != 200 {
				t.Fatalf("expected only initial 200 bytes delivered before abort, got %d", len(got))
			}
		})
	}
}

func TestStreamResumeSkipsNonResumableResponsesAndHonorsCancel(t *testing.T) {
	getReq, _ := http.NewRequest(http.MethodGet, "https://emby.example/item", nil)
	postReq, _ := http.NewRequest(http.MethodPost, "https://emby.example/item", nil)

	// Gzipped 206 must not be resumed
	gzipResp := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Encoding": []string{"gzip"},
			"Content-Range":    []string{"bytes 0-1023/2048"},
			"Content-Type":     []string{"video/mp4"},
		},
		Body: io.NopCloser(strings.NewReader("")),
	}
	if _, ok := extractStreamResumeSpec(getReq, gzipResp); ok {
		t.Fatal("gzipped 206 response must not be resumable")
	}

	// JSON / HLS must not be resumed
	for _, ct := range []string{"application/json", "application/vnd.apple.mpegurl", "text/plain"} {
		resp := &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: 200 << 10,
			Header: http.Header{
				"Accept-Ranges": []string{"bytes"},
				"Content-Type":  []string{ct},
			},
			Body: io.NopCloser(strings.NewReader("")),
		}
		if _, ok := extractStreamResumeSpec(getReq, resp); ok {
			t.Fatalf("content-type %s must not be resumable", ct)
		}
	}

	// POST must not be resumed
	postResp := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header:     http.Header{"Content-Range": []string{"bytes 0-100/200"}, "Content-Type": []string{"video/mp4"}},
		Body:       io.NopCloser(strings.NewReader("")),
	}
	if _, ok := extractStreamResumeSpec(postReq, postResp); ok {
		t.Fatal("POST request must not be resumable")
	}

	// Canceled context must not invoke refetch
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var refetchCalled atomic.Int32
	rb := newResumableStreamBody(
		ctx,
		&failingAfterReader{data: nil, err: io.ErrUnexpectedEOF},
		streamResumeSpec{rangeStart: 0, rangeEnd: 99, expectedLen: 100, entityTotal: 100},
		func(ctx context.Context, startOffset, endOffset int64) (*http.Response, error) {
			refetchCalled.Add(1)
			return nil, errors.New("should not run")
		},
		nil,
	)
	rb.backoffs = []time.Duration{0}
	_, err := io.ReadAll(rb)
	if err == nil {
		t.Fatal("expected read error on canceled context")
	}
	if refetchCalled.Load() != 0 {
		t.Fatalf("refetch must not run after context cancel, called %d times", refetchCalled.Load())
	}
}

func TestEdgeAgentTicketStreamAutoResumesUpstreamDrop(t *testing.T) {
	payload := make([]byte, 192<<10)
	_, _ = rand.Read(payload)

	origin, originReqs := newFlakyMediaServer(t, payload, 50<<10, 2, `"edge-etag"`)

	const token = "test-edge-resume-token-0123456789abcdef"
	agent := newEdgeAgent(edgeAgentConfig{
		MasterURL: "http://127.0.0.1:1",
		NodeID:    11,
		Token:     token,
	})
	agentSrv := httptest.NewServer(agent.handler())
	defer agentSrv.Close()

	sealed, err := sealEdgePlaybackTicket(token, edgePlaybackTicket{
		NodeID:      11,
		SiteID:      5,
		ShareUserID: 3,
		TargetURL:   origin.URL + "/emby/Videos/99/stream.mkv",
		ExpiresAt:   time.Now().Add(5 * time.Minute).Unix(),
		FollowRedir: true,
	})
	if err != nil {
		t.Fatalf("seal ticket: %v", err)
	}

	req, _ := http.NewRequest(http.MethodGet, agentSrv.URL+edgeTicketPathPrefix+sealed+"/stream.mkv", nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", len(payload)-1))
	resp, err := agentSrv.Client().Do(req)
	if err != nil {
		t.Fatalf("edge agent request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206 from edge agent, got %d", resp.StatusCode)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("edge agent ReadAll failed despite upstream drop auto-resume: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("edge agent stream corrupted: got %d bytes, want %d bytes", len(got), len(payload))
	}
	if originReqs.Load() != 3 {
		t.Fatalf("expected 3 upstream requests (1 initial + 2 auto-resumes), got %d", originReqs.Load())
	}
}

type failingAfterReader struct {
	data []byte
	pos  int
	err  error
}

func (f *failingAfterReader) Read(p []byte) (int, error) {
	if f.pos < len(f.data) {
		n := copy(p, f.data[f.pos:])
		f.pos += n
		return n, nil
	}
	return 0, f.err
}

func (f *failingAfterReader) Close() error { return nil }
