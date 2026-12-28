package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	streamResumeMin200Bytes              = int64(64 << 10) // 64 KiB
	streamResumeMaxConsecutiveNoProgress = 3
	streamResumeMaxTotalAttempts         = 16
)

var (
	errStreamResumeAbort = errors.New("stream resume aborted")
	defaultResumeBackoff = []time.Duration{
		50 * time.Millisecond,
		250 * time.Millisecond,
		700 * time.Millisecond,
	}
)

type streamResumeSpec struct {
	rangeStart  int64
	rangeEnd    int64 // inclusive
	expectedLen int64
	entityTotal int64 // -1 if unknown ('*')
	strongETag  string
	initialHost string
}

func strongETagValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "W/") || strings.HasPrefix(trimmed, "w/") {
		return ""
	}
	return trimmed
}

func parseContentRangeHeader(raw string) (start, end, total int64, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 7 || !strings.EqualFold(trimmed[:6], "bytes ") {
		return 0, 0, 0, false
	}
	rest := strings.TrimSpace(trimmed[6:])
	rangePart, totalPart, hasSlash := strings.Cut(rest, "/")
	if !hasSlash || rangePart == "" || totalPart == "" || rangePart == "*" {
		return 0, 0, 0, false
	}
	startStr, endStr, hasDash := strings.Cut(rangePart, "-")
	if !hasDash || startStr == "" || endStr == "" {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	e, err2 := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err1 != nil || err2 != nil || s < 0 || e < s {
		return 0, 0, 0, false
	}
	totalPart = strings.TrimSpace(totalPart)
	if totalPart == "*" {
		return s, e, -1, true
	}
	t, err3 := strconv.ParseInt(totalPart, 10, 64)
	if err3 != nil || t <= 0 || e >= t {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

func isNonResumableContentType(rawCT string) bool {
	ct := strings.ToLower(strings.TrimSpace(rawCT))
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	if ct == "" {
		return false
	}
	if strings.HasPrefix(ct, "text/") || strings.HasPrefix(ct, "image/") {
		return true
	}
	switch ct {
	case "application/json",
		"application/javascript",
		"application/x-javascript",
		"application/xml",
		"application/xhtml+xml",
		"application/vnd.apple.mpegurl",
		"application/x-mpegurl",
		"application/dash+xml":
		return true
	}
	return strings.HasSuffix(ct, "+json") || strings.HasSuffix(ct, "+xml")
}

func isResumable200MediaContentType(rawCT string) bool {
	ct := strings.ToLower(strings.TrimSpace(rawCT))
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	if ct == "" {
		return true
	}
	if strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "audio/") {
		return true
	}
	switch ct {
	case "application/octet-stream",
		"binary/octet-stream",
		"application/mp4",
		"application/x-matroska",
		"application/x-mpegts":
		return true
	}
	return false
}

func headerAcceptsByteRanges(h http.Header) bool {
	for _, v := range h.Values("Accept-Ranges") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "bytes") {
				return true
			}
		}
	}
	return false
}

func responseHostKey(resp *http.Response) string {
	if resp == nil || resp.Request == nil || resp.Request.URL == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(resp.Request.URL.Host))
}

// extractStreamResumeSpec determines whether an upstream media response has a
// deterministic byte range that can be transparently resumed via Range requests
// if the upstream connection drops mid-stream.
func extractStreamResumeSpec(req *http.Request, resp *http.Response) (streamResumeSpec, bool) {
	if req == nil || req.Method != http.MethodGet {
		return streamResumeSpec{}, false
	}
	if req.Body != nil && req.Body != http.NoBody {
		return streamResumeSpec{}, false
	}
	if resp == nil || resp.Body == nil {
		return streamResumeSpec{}, false
	}
	if ce := strings.TrimSpace(resp.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
		return streamResumeSpec{}, false
	}
	rawCT := resp.Header.Get("Content-Type")
	if isNonResumableContentType(rawCT) {
		return streamResumeSpec{}, false
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		s, e, t, ok := parseContentRangeHeader(resp.Header.Get("Content-Range"))
		if !ok {
			return streamResumeSpec{}, false
		}
		expectedLen := e - s + 1
		if expectedLen <= 0 {
			return streamResumeSpec{}, false
		}
		if resp.ContentLength > 0 && resp.ContentLength != expectedLen {
			return streamResumeSpec{}, false
		}
		return streamResumeSpec{
			rangeStart:  s,
			rangeEnd:    e,
			expectedLen: expectedLen,
			entityTotal: t,
			strongETag:  strongETagValue(resp.Header.Get("ETag")),
			initialHost: responseHostKey(resp),
		}, true
	case http.StatusOK:
		if resp.ContentLength < streamResumeMin200Bytes {
			return streamResumeSpec{}, false
		}
		if !headerAcceptsByteRanges(resp.Header) || !isResumable200MediaContentType(rawCT) {
			return streamResumeSpec{}, false
		}
		return streamResumeSpec{
			rangeStart:  0,
			rangeEnd:    resp.ContentLength - 1,
			expectedLen: resp.ContentLength,
			entityTotal: resp.ContentLength,
			strongETag:  strongETagValue(resp.Header.Get("ETag")),
			initialHost: responseHostKey(resp),
		}, true
	default:
		return streamResumeSpec{}, false
	}
}

type streamResumeRefetchFunc func(ctx context.Context, startOffset, endOffset int64) (*http.Response, error)

type resumableStreamBody struct {
	ctx                   context.Context
	cancel                context.CancelFunc
	spec                  streamResumeSpec
	refetch               streamResumeRefetchFunc
	onResumed             func(offset int64, attempt int, cause error)
	backoffs              []time.Duration
	maxConsecutive        int
	maxTotal              int
	delivered             int64
	totalResumes          int
	consecutiveNoProgress int
	pendingErr            error

	mu        sync.Mutex
	body      io.ReadCloser
	closed    atomic.Bool
	closeCh   chan struct{}
	closeOnce sync.Once
}

func newResumableStreamBody(
	ctx context.Context,
	initial io.ReadCloser,
	spec streamResumeSpec,
	refetch streamResumeRefetchFunc,
	onResumed func(offset int64, attempt int, cause error),
) *resumableStreamBody {
	if ctx == nil {
		ctx = context.Background()
	}
	childCtx, cancel := context.WithCancel(ctx)
	return &resumableStreamBody{
		ctx:            childCtx,
		cancel:         cancel,
		body:           initial,
		spec:           spec,
		refetch:        refetch,
		onResumed:      onResumed,
		backoffs:       defaultResumeBackoff,
		maxConsecutive: streamResumeMaxConsecutiveNoProgress,
		maxTotal:       streamResumeMaxTotalAttempts,
		closeCh:        make(chan struct{}),
	}
}

func (r *resumableStreamBody) currentBody() io.ReadCloser {
	r.mu.Lock()
	b := r.body
	r.mu.Unlock()
	return b
}

func (r *resumableStreamBody) swapBody(next io.ReadCloser) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed.Load() {
		if next != nil {
			_ = next.Close()
		}
		return false
	}
	old := r.body
	r.body = next
	if old != nil && old != next {
		_ = old.Close()
	}
	return true
}

func (r *resumableStreamBody) Close() error {
	r.closed.Store(true)
	r.closeOnce.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}
		close(r.closeCh)
	})
	r.mu.Lock()
	b := r.body
	r.body = nil
	r.mu.Unlock()
	if b != nil {
		return b.Close()
	}
	return nil
}

func (r *resumableStreamBody) shouldResume(err error) bool {
	if err == nil || r.closed.Load() || r.ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, errStreamResumeAbort) {
		return false
	}
	return r.delivered < r.spec.expectedLen
}

func (r *resumableStreamBody) waitBackoff(step int) bool {
	if len(r.backoffs) == 0 {
		return !r.closed.Load() && r.ctx.Err() == nil
	}
	idx := step
	if idx < 0 {
		idx = 0
	}
	if idx >= len(r.backoffs) {
		idx = len(r.backoffs) - 1
	}
	d := r.backoffs[idx]
	if d <= 0 {
		return !r.closed.Load() && r.ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-r.ctx.Done():
		return false
	case <-r.closeCh:
		return false
	case <-timer.C:
		return !r.closed.Load() && r.ctx.Err() == nil
	}
}

func (r *resumableStreamBody) validateResumedResponse(resp *http.Response, wantStart int64) bool {
	if resp == nil || resp.Body == nil || resp.StatusCode != http.StatusPartialContent {
		return false
	}
	if resp.ContentLength == 0 {
		return false
	}
	if ce := strings.TrimSpace(resp.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
		return false
	}
	rStart, rEnd, rTotal, ok := parseContentRangeHeader(resp.Header.Get("Content-Range"))
	if !ok || rStart != wantStart || rEnd < rStart {
		return false
	}
	if r.spec.entityTotal > 0 && rTotal > 0 && rTotal != r.spec.entityTotal {
		return false
	}
	if r.spec.strongETag != "" && r.spec.initialHost != "" && responseHostKey(resp) == r.spec.initialHost {
		if resumedTag := strongETagValue(resp.Header.Get("ETag")); resumedTag != "" && resumedTag != r.spec.strongETag {
			return false
		}
	}
	return true
}

func isTransientStreamResumeStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func (r *resumableStreamBody) tryResume(origErr error) error {
	// Never return raw io.EOF when resuming a truncated stream; normalize to ErrUnexpectedEOF
	// so ReverseProxy and Edge quality telemetry always recognize the premature abort.
	if origErr == io.EOF {
		origErr = io.ErrUnexpectedEOF
	}
	if r.refetch == nil {
		return origErr
	}
	// Release the dead upstream connection BEFORE opening the resumed request so
	// origin servers with tight per-account stream caps (e.g., MaxStreams=1) free the slot.
	r.mu.Lock()
	deadBody := r.body
	r.body = nil
	r.mu.Unlock()
	if deadBody != nil {
		_ = deadBody.Close()
	}

	nextOffset := r.spec.rangeStart + r.delivered
	for r.consecutiveNoProgress < r.maxConsecutive && r.totalResumes < r.maxTotal {
		if !r.waitBackoff(r.consecutiveNoProgress) {
			if r.ctx.Err() != nil {
				return r.ctx.Err()
			}
			return origErr
		}
		r.consecutiveNoProgress++
		r.totalResumes++
		attempt := r.totalResumes

		newResp, err := r.refetch(r.ctx, nextOffset, r.spec.rangeEnd)
		if err != nil {
			if errors.Is(err, errStreamResumeAbort) || r.ctx.Err() != nil || r.closed.Load() {
				if r.ctx.Err() != nil {
					return r.ctx.Err()
				}
				return origErr
			}
			continue
		}
		if newResp == nil {
			continue
		}
		if !r.validateResumedResponse(newResp, nextOffset) {
			statusCode := newResp.StatusCode
			if newResp.Body != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(newResp.Body, 4096))
				_ = newResp.Body.Close()
			}
			if isTransientStreamResumeStatus(statusCode) {
				continue
			}
			// Origin returned non-206 or mismatched entity/range; do not splice or hammer.
			return origErr
		}
		if !r.swapBody(newResp.Body) {
			return context.Canceled
		}
		if r.onResumed != nil {
			r.onResumed(nextOffset, attempt, origErr)
		}
		return nil
	}
	return origErr
}

func (r *resumableStreamBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		remaining := r.spec.expectedLen - r.delivered
		if remaining <= 0 {
			return 0, io.EOF
		}
		if r.pendingErr != nil {
			err := r.pendingErr
			r.pendingErr = nil
			if r.shouldResume(err) {
				if resumeErr := r.tryResume(err); resumeErr == nil {
					continue
				} else {
					return 0, resumeErr
				}
			}
			if err == io.EOF && r.delivered < r.spec.expectedLen {
				return 0, io.ErrUnexpectedEOF
			}
			return 0, err
		}

		cur := r.currentBody()
		if cur == nil {
			return 0, io.EOF
		}
		readBuf := p
		if int64(len(readBuf)) > remaining {
			readBuf = p[:remaining]
		}
		n, err := cur.Read(readBuf)
		if n > 0 {
			r.delivered += int64(n)
			r.consecutiveNoProgress = 0
			if err != nil && r.delivered < r.spec.expectedLen {
				// Deliver already-read bytes immediately and resume on the next Read.
				r.pendingErr = err
				return n, nil
			}
			if r.delivered >= r.spec.expectedLen {
				return n, nil
			}
			return n, nil
		}
		if err != nil {
			if r.delivered >= r.spec.expectedLen {
				return 0, io.EOF
			}
			if r.shouldResume(err) {
				if resumeErr := r.tryResume(err); resumeErr == nil {
					continue
				} else {
					return 0, resumeErr
				}
			}
			if err == io.EOF {
				return 0, io.ErrUnexpectedEOF
			}
			return 0, err
		}
	}
}

// streamResumeTransport wraps an http.RoundTripper (such as the master reverse
// proxy transport stack including redirect follower and failover lines) to
// transparently resume byte-range media streams on mid-stream upstream drops.
type streamResumeTransport struct {
	base     http.RoundTripper
	siteName string
}

func (t *streamResumeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	spec, ok := extractStreamResumeSpec(req, resp)
	if !ok {
		return resp, nil
	}
	baseReq := req.Clone(req.Context())
	baseReq.Body = nil
	baseReq.GetBody = nil
	baseReq.ContentLength = 0
	baseReq.Header.Del("If-None-Match")
	baseReq.Header.Del("If-Modified-Since")
	baseReq.Header.Del("If-Range")

	siteName := t.siteName
	resp.Body = newResumableStreamBody(
		req.Context(),
		resp.Body,
		spec,
		func(ctx context.Context, startOffset, endOffset int64) (*http.Response, error) {
			resumeReq := baseReq.Clone(ctx)
			resumeReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", startOffset, endOffset))
			return t.base.RoundTrip(resumeReq)
		},
		func(offset int64, attempt int, cause error) {
			log.Printf("[%s] upstream stream auto-resumed (offset=%d, attempt=%d): %v", siteName, offset, attempt, cause)
		},
	)
	return resp, nil
}
