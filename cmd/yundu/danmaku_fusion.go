package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type danmakuRouteKind int

const (
	dmRouteDisallowed danmakuRouteKind = iota
	dmRouteSearchAnime
	dmRouteSearchEpisodes
	dmRouteBangumi
	dmRouteCommentByID
	dmRouteCommentByURL
	dmRouteMatch
	dmRouteSegmentComment
	dmRouteFongmi
)

const (
	danmakuVirtualIDStart int32 = 100_000_001
	danmakuVirtualIDLimit int32 = math.MaxInt32 - 1000
	danmakuIDMapMaxSize         = 100_000

	danmakuSearchFanoutTimeout = 4 * time.Second
	danmakuMatchFailoverTimout = 8 * time.Second
)

var (
	danmakuSlugPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	danmakuDigitsOnly  = regexp.MustCompile(`^[0-9]+$`)
)

func shareUserDanmakuSlug(username, routePrefix string) string {
	prefix := strings.Trim(strings.TrimSpace(routePrefix), "/")
	if prefix != "" && danmakuSlugPattern.MatchString(prefix) {
		return prefix
	}
	name := strings.TrimSpace(username)
	if name != "" && danmakuSlugPattern.MatchString(name) {
		return name
	}
	return "u"
}

func isValidDanmakuSlugFormat(slug string) bool {
	return danmakuSlugPattern.MatchString(slug)
}

func isAllASCIIDigits(s string) bool {
	return danmakuDigitsOnly.MatchString(s)
}

// classifyDanmakuRequest enforces a strict allowlist of player-facing danmaku
// endpoints so share users can never reach upstream admin/log/favorite/upload APIs.
func classifyDanmakuRequest(method, restPath string) (danmakuRouteKind, string, bool) {
	if restPath == "" {
		return dmRouteDisallowed, "", false
	}
	if strings.Contains(restPath, `\`) || strings.Contains(restPath, "..") || strings.Contains(restPath, "//") {
		return dmRouteDisallowed, "", false
	}
	for i := 0; i < len(restPath); i++ {
		if restPath[i] < 0x20 || restPath[i] == 0x7f {
			return dmRouteDisallowed, "", false
		}
	}
	lower := strings.ToLower(restPath)
	for _, bad := range []string{"%2e", "%2f", "%5c", "%00"} {
		if strings.Contains(lower, bad) {
			return dmRouteDisallowed, "", false
		}
	}
	if !strings.HasPrefix(restPath, "/") {
		return dmRouteDisallowed, "", false
	}

	switch method {
	case http.MethodGet, http.MethodHead:
		exact := lower
		if len(exact) > 1 && strings.HasSuffix(exact, "/") {
			exact = strings.TrimSuffix(exact, "/")
		}
		switch exact {
		case "/api/v2/search/anime":
			return dmRouteSearchAnime, "", true
		case "/api/v2/search/episodes":
			return dmRouteSearchEpisodes, "", true
		case "/api/v2/comment":
			return dmRouteCommentByURL, "", true
		case "/api/v2/fongmi/danmaku", "/danmaku", "/danmaku/api/v2/fongmi/danmaku":
			return dmRouteFongmi, "", true
		}
		if strings.HasPrefix(lower, "/api/v2/bangumi/") {
			id := restPath[len("/api/v2/bangumi/"):]
			if id != "" && !strings.Contains(id, "/") {
				return dmRouteBangumi, id, true
			}
			return dmRouteDisallowed, "", false
		}
		if strings.HasPrefix(lower, "/api/v2/comment/") {
			id := restPath[len("/api/v2/comment/"):]
			if id != "" && !strings.Contains(id, "/") {
				return dmRouteCommentByID, id, true
			}
			return dmRouteDisallowed, "", false
		}
	case http.MethodPost:
		exact := lower
		if len(exact) > 1 && strings.HasSuffix(exact, "/") {
			exact = strings.TrimSuffix(exact, "/")
		}
		switch exact {
		case "/api/v2/match":
			return dmRouteMatch, "", true
		case "/api/v2/segmentcomment":
			return dmRouteSegmentComment, "", true
		case "/api/v2/fongmi/danmaku", "/danmaku", "/danmaku/api/v2/fongmi/danmaku":
			return dmRouteFongmi, "", true
		}
	}
	return dmRouteDisallowed, "", false
}

type danmakuRawKey struct {
	sourceID int64
	rawID    string
}

type danmakuIDRef struct {
	sourceID  int64
	rawID     string
	updatedAt int64
}

type danmakuIDMap struct {
	next    int32
	forward map[danmakuRawKey]int32
	reverse map[int32]danmakuIDRef
}

func newDanmakuIDMap() danmakuIDMap {
	return danmakuIDMap{
		next:    danmakuVirtualIDStart,
		forward: make(map[danmakuRawKey]int32),
		reverse: make(map[int32]danmakuIDRef),
	}
}

func (m *danmakuIDMap) allocateLocked(sourceID int64, rawID string, nowUnix int64) int32 {
	key := danmakuRawKey{sourceID: sourceID, rawID: rawID}
	if vid, ok := m.forward[key]; ok {
		if ref, rok := m.reverse[vid]; rok {
			ref.updatedAt = nowUnix
			m.reverse[vid] = ref
		}
		return vid
	}
	if len(m.reverse) >= danmakuIDMapMaxSize {
		m.evictOldestLocked(danmakuIDMapMaxSize / 5)
	}
	for attempts := 0; attempts < 16; attempts++ {
		if m.next >= danmakuVirtualIDLimit || m.next < danmakuVirtualIDStart {
			m.next = danmakuVirtualIDStart
		}
		vid := m.next
		m.next++
		if _, exists := m.reverse[vid]; exists {
			continue
		}
		m.forward[key] = vid
		m.reverse[vid] = danmakuIDRef{
			sourceID:  sourceID,
			rawID:     rawID,
			updatedAt: nowUnix,
		}
		return vid
	}
	// Fallback: overwrite oldest entry if ring somehow saturated.
	m.evictOldestLocked(1024)
	vid := m.next
	if vid < danmakuVirtualIDStart || vid >= danmakuVirtualIDLimit {
		vid = danmakuVirtualIDStart
	}
	m.next = vid + 1
	m.forward[key] = vid
	m.reverse[vid] = danmakuIDRef{sourceID: sourceID, rawID: rawID, updatedAt: nowUnix}
	return vid
}

func (m *danmakuIDMap) evictOldestLocked(count int) {
	if count <= 0 || len(m.reverse) == 0 {
		return
	}
	// Single-pass threshold cutoff avoids sorting 100k items.
	var minTS int64 = math.MaxInt64
	var maxTS int64
	for _, ref := range m.reverse {
		if ref.updatedAt < minTS {
			minTS = ref.updatedAt
		}
		if ref.updatedAt > maxTS {
			maxTS = ref.updatedAt
		}
	}
	cutoff := minTS + (maxTS-minTS)/4
	removed := 0
	for vid, ref := range m.reverse {
		if ref.updatedAt <= cutoff || removed < count && minTS == maxTS {
			delete(m.reverse, vid)
			delete(m.forward, danmakuRawKey{sourceID: ref.sourceID, rawID: ref.rawID})
			removed++
			if removed >= count {
				return
			}
		}
	}
}

func (m *danmakuIDMap) deleteSourceLocked(sourceID int64) {
	for vid, ref := range m.reverse {
		if ref.sourceID == sourceID {
			delete(m.reverse, vid)
			delete(m.forward, danmakuRawKey{sourceID: ref.sourceID, rawID: ref.rawID})
		}
	}
}

type danmakuIDRegistry struct {
	mu       sync.RWMutex
	animes   danmakuIDMap
	episodes danmakuIDMap
}

func newDanmakuIDRegistry() *danmakuIDRegistry {
	return &danmakuIDRegistry{
		animes:   newDanmakuIDMap(),
		episodes: newDanmakuIDMap(),
	}
}

func isDanmakuVirtualID(id int32) bool {
	return id >= danmakuVirtualIDStart
}

func (r *danmakuIDRegistry) mapAnime(sourceID int64, rawID string) int32 {
	rawID = strings.TrimSpace(rawID)
	if sourceID <= 0 || rawID == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.animes.allocateLocked(sourceID, rawID, time.Now().Unix())
}

func (r *danmakuIDRegistry) mapEpisode(sourceID int64, rawID string) int32 {
	rawID = strings.TrimSpace(rawID)
	if sourceID <= 0 || rawID == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.episodes.allocateLocked(sourceID, rawID, time.Now().Unix())
}

func (r *danmakuIDRegistry) lookupAnime(vid int32) (danmakuIDRef, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ref, ok := r.animes.reverse[vid]
	return ref, ok
}

func (r *danmakuIDRegistry) lookupEpisode(vid int32) (danmakuIDRef, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ref, ok := r.episodes.reverse[vid]
	return ref, ok
}

func (r *danmakuIDRegistry) deleteSource(sourceID int64) {
	if r == nil || sourceID <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.animes.deleteSourceLocked(sourceID)
	r.episodes.deleteSourceLocked(sourceID)
}

func jsonIDToString(v any) string {
	switch x := v.(type) {
	case json.Number:
		return strings.TrimSpace(x.String())
	case string:
		return strings.TrimSpace(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return ""
	}
}

func decodeDanmakuJSONObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, errors.New("empty json object")
	}
	return obj, nil
}

func isDanmakuPayloadEmpty(kind danmakuRouteKind, contentType string, body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return true
	}
	ctLower := strings.ToLower(contentType)
	if strings.Contains(ctLower, "xml") || bytes.HasPrefix(trimmed, []byte("<")) {
		return !bytes.Contains(trimmed, []byte("<d ")) && !bytes.Contains(trimmed, []byte("<d>"))
	}
	obj, err := decodeDanmakuJSONObject(trimmed)
	if err != nil {
		return false
	}
	switch kind {
	case dmRouteMatch:
		if matched, ok := obj["isMatched"].(bool); ok && !matched {
			return true
		}
		matches, _ := obj["matches"].([]any)
		return len(matches) == 0
	case dmRouteSearchAnime, dmRouteSearchEpisodes:
		animes, _ := obj["animes"].([]any)
		return len(animes) == 0
	case dmRouteCommentByID, dmRouteCommentByURL, dmRouteSegmentComment, dmRouteFongmi:
		if comments, ok := obj["comments"].([]any); ok {
			return len(comments) == 0
		}
		if danmuku, ok := obj["danmuku"].([]any); ok {
			return len(danmuku) == 0
		}
		if countStr := jsonIDToString(obj["count"]); countStr == "0" {
			return true
		}
		return false
	default:
		return false
	}
}

func routeCacheTTL(kind danmakuRouteKind) time.Duration {
	switch kind {
	case dmRouteSearchAnime, dmRouteSearchEpisodes, dmRouteMatch:
		return danmakuTTLSearch
	case dmRouteBangumi:
		return danmakuTTLBangumi
	case dmRouteCommentByID, dmRouteCommentByURL, dmRouteSegmentComment, dmRouteFongmi:
		return danmakuTTLComment
	default:
		return 0
	}
}

func (a *App) ensureDanmakuState() (*danmakuResponseCache, *danmakuIDRegistry) {
	a.danmakuStateMu.Lock()
	defer a.danmakuStateMu.Unlock()
	if a.danmakuCache == nil {
		a.danmakuCache = newDanmakuResponseCache()
	}
	if a.danmakuIDs == nil {
		a.danmakuIDs = newDanmakuIDRegistry()
	}
	return a.danmakuCache, a.danmakuIDs
}

func (a *App) invalidateDanmakuSource(sourceID int64, purgeIDs bool) {
	if sourceID <= 0 {
		return
	}
	a.danmakuStateMu.Lock()
	cache := a.danmakuCache
	ids := a.danmakuIDs
	a.danmakuStateMu.Unlock()
	if cache != nil {
		cache.invalidateSource(sourceID)
	}
	if purgeIDs && ids != nil {
		ids.deleteSource(sourceID)
	}
}

func findAssignedDanmakuSource(sources []DanmakuSource, sourceID int64) (DanmakuSource, bool) {
	for _, s := range sources {
		if s.ID == sourceID {
			return s, true
		}
	}
	return DanmakuSource{}, false
}

func rewriteDanmakuAnimeItem(item map[string]any, source DanmakuSource, ids *danmakuIDRegistry, annotate bool, rewriteEpisodes bool) {
	if rawAnimeID := jsonIDToString(item["animeId"]); rawAnimeID != "" {
		if vid := ids.mapAnime(source.ID, rawAnimeID); vid > 0 {
			item["animeId"] = vid
		}
	}
	if annotate && strings.TrimSpace(source.Name) != "" {
		suffix := " [" + strings.TrimSpace(source.Name) + "]"
		if title, ok := item["animeTitle"].(string); ok && title != "" && !strings.HasSuffix(title, suffix) {
			item["animeTitle"] = title + suffix
		}
	}
	if rewriteEpisodes {
		if eps, ok := item["episodes"].([]any); ok {
			for _, epRaw := range eps {
				if ep, ok := epRaw.(map[string]any); ok {
					if rawEpID := jsonIDToString(ep["episodeId"]); rawEpID != "" {
						if vid := ids.mapEpisode(source.ID, rawEpID); vid > 0 {
							ep["episodeId"] = vid
						}
					}
				}
			}
		}
	}
}

func readDanmakuRequestBody(r *http.Request) ([]byte, int) {
	if r.Body == nil {
		return nil, 0
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, danmakuMaxReqBodyBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest
	}
	if int64(len(buf)) > danmakuMaxReqBodyBytes {
		return nil, http.StatusRequestEntityTooLarge
	}
	return buf, 0
}

func (a *App) fetchDanmakuUpstream(
	ctx context.Context,
	src DanmakuSource,
	method string,
	restPath string,
	rawQuery string,
	reqBody []byte,
	reqHeaders http.Header,
	passthroughAcceptEncoding bool,
	timeout time.Duration,
	cacheTTL time.Duration,
	kind danmakuRouteKind,
) (danmakuCachedResponse, error) {
	cache, _ := a.ensureDanmakuState()
	// Snapshot all request headers synchronously so the detached SingleFlight
	// goroutine never reads the live http.Request header map.
	hdrAccept := reqHeaders.Get("Accept")
	hdrAcceptLang := reqHeaders.Get("Accept-Language")
	hdrContentType := reqHeaders.Get("Content-Type")
	hdrIfNoneMatch := reqHeaders.Get("If-None-Match")
	hdrIfModifiedSince := reqHeaders.Get("If-Modified-Since")
	hdrUA := strings.TrimSpace(reqHeaders.Get("User-Agent"))
	if hdrUA == "" {
		hdrUA = "Yundu-Danmaku/" + appVersion
	}
	acceptEnc := ""
	if passthroughAcceptEncoding {
		acceptEnc = reqHeaders.Get("Accept-Encoding")
	}
	conditional := hdrIfNoneMatch != "" || hdrIfModifiedSince != ""
	cacheable := (method == http.MethodGet || method == http.MethodPost) && !conditional
	key := ""
	if cacheable && cacheTTL > 0 {
		key = danmakuCacheKey(src.ID, method, restPath, rawQuery, reqBody, acceptEnc)
	}

	doFetch := func(fetchCtx context.Context) (danmakuCachedResponse, error) {
		upstreamURL, err := buildDanmakuUpstreamURL(src.UpstreamURL, restPath, rawQuery)
		if err != nil {
			return danmakuCachedResponse{}, err
		}
		target, _, useEdge, err := a.resolveDanmakuEgress(src.EgressNodeID)
		if err != nil {
			return danmakuCachedResponse{}, err
		}
		if useEdge {
			fetchCtx = withEdgeEgressTarget(fetchCtx, target)
		}
		var bodyReader io.Reader
		if method == http.MethodPost && len(reqBody) > 0 {
			bodyReader = bytes.NewReader(reqBody)
		}
		outReq, err := http.NewRequestWithContext(fetchCtx, method, upstreamURL, bodyReader) // #nosec G704 -- host/scheme come exclusively from validated admin-configured danmaku_sources.upstream_url; restPath is strictly allowlisted.
		if err != nil {
			return danmakuCachedResponse{}, err
		}
		if hdrAccept != "" {
			outReq.Header.Set("Accept", hdrAccept)
		}
		if hdrAcceptLang != "" {
			outReq.Header.Set("Accept-Language", hdrAcceptLang)
		}
		if hdrContentType != "" {
			outReq.Header.Set("Content-Type", hdrContentType)
		}
		if !cacheable {
			if hdrIfNoneMatch != "" {
				outReq.Header.Set("If-None-Match", hdrIfNoneMatch)
			}
			if hdrIfModifiedSince != "" {
				outReq.Header.Set("If-Modified-Since", hdrIfModifiedSince)
			}
		}
		if passthroughAcceptEncoding && acceptEnc != "" {
			outReq.Header.Set("Accept-Encoding", acceptEnc)
		}
		outReq.Header.Set("User-Agent", hdrUA)
		resp, err := a.newDanmakuClient(timeout, useEdge).Do(outReq) // #nosec G704 -- validated admin config upstream routed through edge egress when bound.
		if err != nil {
			return danmakuCachedResponse{}, err
		}
		defer resp.Body.Close()

		maxBytes := danmakuMaxRespBodyBytes
		if maxBytes <= 0 {
			maxBytes = 16 << 20
		}
		noBodyStatus := resp.StatusCode == http.StatusNotModified || resp.StatusCode == http.StatusNoContent || (resp.StatusCode >= 100 && resp.StatusCode < 200)
		if resp.ContentLength > maxBytes {
			return danmakuCachedResponse{}, errors.New("danmaku response exceeds size limit")
		}
		rawCT := strings.TrimSpace(resp.Header.Get("Content-Type"))
		allowedCT, ctOK := isAllowedDanmakuMediaType(rawCT)
		if rawCT != "" && !ctOK {
			return danmakuCachedResponse{}, errors.New("unsupported danmaku content type")
		}
		var bodyBytes []byte
		if method != http.MethodHead && !noBodyStatus {
			limited, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
			if readErr != nil {
				return danmakuCachedResponse{}, readErr
			}
			if int64(len(limited)) > maxBytes {
				return danmakuCachedResponse{}, errors.New("danmaku response exceeds size limit")
			}
			bodyBytes = limited
			if rawCT == "" && len(bodyBytes) > 0 {
				if strings.TrimSpace(resp.Header.Get("Content-Encoding")) != "" {
					return danmakuCachedResponse{}, errors.New("missing danmaku content type")
				}
				sniffed := strings.ToLower(strings.TrimSpace(http.DetectContentType(bodyBytes)))
				if strings.HasPrefix(sniffed, "text/plain") {
					allowedCT = "text/plain; charset=utf-8"
				} else {
					return danmakuCachedResponse{}, errors.New("unsupported danmaku content type")
				}
			}
		}
		ce := ""
		if v := strings.TrimSpace(resp.Header.Get("Content-Encoding")); v != "" && !resp.Uncompressed {
			ce = v
		}
		cl := int64(len(bodyBytes))
		if method == http.MethodHead {
			cl = resp.ContentLength
		}
		return danmakuCachedResponse{
			statusCode:      resp.StatusCode,
			contentType:     allowedCT,
			contentEncoding: ce,
			contentLength:   cl,
			etag:            resp.Header.Get("ETag"),
			cacheControl:    resp.Header.Get("Cache-Control"),
			lastModified:    resp.Header.Get("Last-Modified"),
			vary:            resp.Header.Get("Vary"),
			body:            bodyBytes,
			size:            int64(len(bodyBytes)),
		}, nil
	}

	if !cacheable || cacheTTL <= 0 {
		return doFetch(ctx)
	}
	shouldCache := func(resp danmakuCachedResponse) bool {
		if resp.statusCode != http.StatusOK || len(resp.body) == 0 {
			return false
		}
		if resp.contentEncoding != "" {
			// Compressed responses are cached when client requested that encoding.
			return true
		}
		return !isDanmakuPayloadEmpty(kind, resp.contentType, resp.body)
	}
	resp, _, err := cache.do(ctx, key, src.ID, cacheTTL, timeout, shouldCache, doFetch)
	return resp, err
}

func (a *App) writeDanmakuResponse(w http.ResponseWriter, r *http.Request, userID int64, resp danmakuCachedResponse) {
	dst := w.Header()
	if resp.contentType != "" {
		dst.Set("Content-Type", resp.contentType)
	}
	if resp.contentEncoding != "" {
		dst.Set("Content-Encoding", resp.contentEncoding)
	}
	if resp.cacheControl != "" {
		dst.Set("Cache-Control", resp.cacheControl)
	}
	if resp.etag != "" {
		dst.Set("ETag", resp.etag)
	}
	if resp.lastModified != "" {
		dst.Set("Last-Modified", resp.lastModified)
	}
	if resp.vary != "" {
		dst.Set("Vary", resp.vary)
	}
	noBodyStatus := resp.statusCode == http.StatusNotModified || resp.statusCode == http.StatusNoContent || (resp.statusCode >= 100 && resp.statusCode < 200)
	if !noBodyStatus {
		if r.Method == http.MethodHead {
			if resp.contentLength >= 0 {
				dst.Set("Content-Length", strconv.FormatInt(resp.contentLength, 10))
			}
		} else {
			dst.Set("Content-Length", strconv.Itoa(len(resp.body)))
		}
	}
	setDanmakuSecurityHeaders(w)
	setDanmakuCORSHeaders(w)
	w.WriteHeader(resp.statusCode)
	var written int64
	if r.Method != http.MethodHead && !noBodyStatus && len(resp.body) > 0 {
		n, _ := w.Write(resp.body) // #nosec G705 -- validated non-active danmaku payload served with CSP sandbox and nosniff.
		written = int64(n)
	}
	if written > 0 && a.pm != nil && a.pm.shares != nil {
		a.pm.shares.recordExternalTraffic(userID, "", written, false, 0, "", time.Now())
	}
}

func (a *App) handleDanmakuMatch(w http.ResponseWriter, r *http.Request, userID int64, sources []DanmakuSource, restPath string) {
	_, ids := a.ensureDanmakuState()
	reqBody, bodyErrStatus := readDanmakuRequestBody(r)
	if bodyErrStatus != 0 {
		msg := "请求体读取失败"
		if bodyErrStatus == http.StatusRequestEntityTooLarge {
			msg = "弹幕匹配请求体超出大小限制"
		}
		a.jsonErr(w, bodyErrStatus, msg)
		return
	}
	perSourceTimeout := danmakuProxyTimeout
	if len(sources) > 1 {
		perSourceTimeout = danmakuMatchFailoverTimout
	}
	var fallbackEmpty *danmakuCachedResponse
	for _, src := range sources {
		resp, err := a.fetchDanmakuUpstream(
			r.Context(), src, http.MethodPost, restPath, r.URL.RawQuery,
			reqBody, r.Header, false, perSourceTimeout, routeCacheTTL(dmRouteMatch), dmRouteMatch,
		)
		if err != nil {
			continue
		}
		if resp.statusCode == http.StatusTooManyRequests || resp.statusCode >= 500 {
			continue
		}
		if resp.statusCode != http.StatusOK {
			continue
		}
		obj, err := decodeDanmakuJSONObject(resp.body)
		if err != nil {
			continue
		}
		matches, _ := obj["matches"].([]any)
		matched, hasFlag := obj["isMatched"].(bool)
		if len(matches) == 0 || (hasFlag && !matched) {
			if fallbackEmpty == nil {
				cp := resp
				fallbackEmpty = &cp
			}
			continue
		}
		for _, mRaw := range matches {
			if m, ok := mRaw.(map[string]any); ok {
				if rawAnimeID := jsonIDToString(m["animeId"]); rawAnimeID != "" {
					if vid := ids.mapAnime(src.ID, rawAnimeID); vid > 0 {
						m["animeId"] = vid
					}
				}
				if rawEpID := jsonIDToString(m["episodeId"]); rawEpID != "" {
					if vid := ids.mapEpisode(src.ID, rawEpID); vid > 0 {
						m["episodeId"] = vid
					}
				}
			}
		}
		encoded, err := json.Marshal(obj)
		if err != nil {
			continue
		}
		resp.body = encoded
		resp.contentType = "application/json; charset=utf-8"
		resp.contentEncoding = ""
		resp.etag = ""
		a.writeDanmakuResponse(w, r, userID, resp)
		return
	}
	if fallbackEmpty != nil {
		a.writeDanmakuResponse(w, r, userID, *fallbackEmpty)
		return
	}
	a.jsonErr(w, http.StatusBadGateway, "所有弹幕源均不可用")
}

func (a *App) handleDanmakuSearch(w http.ResponseWriter, r *http.Request, userID int64, sources []DanmakuSource, kind danmakuRouteKind, restPath string) {
	_, ids := a.ensureDanmakuState()
	perSourceTimeout := danmakuProxyTimeout
	if len(sources) > 1 {
		perSourceTimeout = danmakuSearchFanoutTimeout
	}
	type searchOutcome struct {
		ok     bool
		animes []any
	}
	outcomes := make([]searchOutcome, len(sources))
	var wg sync.WaitGroup
	annotate := len(sources) > 1
	rewriteEpisodes := kind == dmRouteSearchEpisodes

	for idx, src := range sources {
		wg.Add(1)
		go func(i int, s DanmakuSource) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), perSourceTimeout)
			defer cancel()
			resp, err := a.fetchDanmakuUpstream(
				ctx, s, http.MethodGet, restPath, r.URL.RawQuery,
				nil, r.Header, false, perSourceTimeout, routeCacheTTL(kind), kind,
			)
			if err != nil || resp.statusCode != http.StatusOK {
				return
			}
			obj, err := decodeDanmakuJSONObject(resp.body)
			if err != nil {
				return
			}
			rawAnimes, ok := obj["animes"].([]any)
			if !ok {
				return
			}
			for _, aRaw := range rawAnimes {
				if item, ok := aRaw.(map[string]any); ok {
					rewriteDanmakuAnimeItem(item, s, ids, annotate, rewriteEpisodes)
				}
			}
			outcomes[i] = searchOutcome{ok: true, animes: rawAnimes}
		}(idx, src)
	}
	wg.Wait()

	anyOK := false
	merged := make([]any, 0)
	for _, out := range outcomes {
		if out.ok {
			anyOK = true
			merged = append(merged, out.animes...)
		}
	}
	if !anyOK {
		a.jsonErr(w, http.StatusBadGateway, "所有弹幕源均不可用")
		return
	}
	encoded, err := json.Marshal(map[string]any{
		"errorCode":    0,
		"success":      true,
		"errorMessage": "",
		"animes":       merged,
	})
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "弹幕搜索结果编码失败")
		return
	}
	a.writeDanmakuResponse(w, r, userID, danmakuCachedResponse{
		statusCode:  http.StatusOK,
		contentType: "application/json; charset=utf-8",
		body:        encoded,
	})
}

func (a *App) handleDanmakuBangumi(w http.ResponseWriter, r *http.Request, userID int64, sources []DanmakuSource, rawIDParam string) {
	_, ids := a.ensureDanmakuState()
	candidates := sources
	upstreamID := rawIDParam
	if parsed, err := strconv.ParseInt(rawIDParam, 10, 32); err == nil {
		vid := int32(parsed)
		if ref, ok := ids.lookupAnime(vid); ok {
			src, assigned := findAssignedDanmakuSource(sources, ref.sourceID)
			if !assigned {
				a.jsonErr(w, http.StatusNotFound, "弹幕资源不存在或无权访问")
				return
			}
			candidates = []DanmakuSource{src}
			upstreamID = ref.rawID
		} else if isDanmakuVirtualID(vid) {
			a.jsonErr(w, http.StatusNotFound, "弹幕资源已过期，请重新搜索")
			return
		}
	}

	upstreamPath := "/api/v2/bangumi/" + url.PathEscape(upstreamID)
	hadAny := false
	allEdgeOffline := true
	for _, src := range candidates {
		hadAny = true
		resp, err := a.fetchDanmakuUpstream(
			r.Context(), src, r.Method, upstreamPath, r.URL.RawQuery,
			nil, r.Header, false, danmakuProxyTimeout, routeCacheTTL(dmRouteBangumi), dmRouteBangumi,
		)
		if err != nil {
			if !errors.Is(err, errEdgeFullNodeUnavailable) {
				allEdgeOffline = false
			}
			continue
		}
		allEdgeOffline = false
		if resp.statusCode == http.StatusTooManyRequests || resp.statusCode >= 500 {
			continue
		}
		if resp.statusCode == http.StatusOK && r.Method != http.MethodHead && len(resp.body) > 0 {
			if obj, decErr := decodeDanmakuJSONObject(resp.body); decErr == nil {
				if bangumi, ok := obj["bangumi"].(map[string]any); ok {
					rewriteDanmakuAnimeItem(bangumi, src, ids, false, true)
					if encoded, encErr := json.Marshal(obj); encErr == nil {
						resp.body = encoded
						resp.contentType = "application/json; charset=utf-8"
						resp.contentEncoding = ""
						resp.etag = ""
					}
				}
			}
		}
		a.writeDanmakuResponse(w, r, userID, resp)
		return
	}
	if hadAny && allEdgeOffline {
		a.jsonErr(w, http.StatusServiceUnavailable, "弹幕出口节点离线或不可用")
		return
	}
	a.jsonErr(w, http.StatusBadGateway, "弹幕剧集详情获取失败")
}

func (a *App) handleDanmakuCommentByID(w http.ResponseWriter, r *http.Request, userID int64, sources []DanmakuSource, rawIDParam string) {
	_, ids := a.ensureDanmakuState()
	candidates := sources
	upstreamID := rawIDParam
	if parsed, err := strconv.ParseInt(rawIDParam, 10, 32); err == nil {
		vid := int32(parsed)
		if ref, ok := ids.lookupEpisode(vid); ok {
			src, assigned := findAssignedDanmakuSource(sources, ref.sourceID)
			if !assigned {
				a.jsonErr(w, http.StatusNotFound, "弹幕资源不存在或无权访问")
				return
			}
			candidates = []DanmakuSource{src}
			upstreamID = ref.rawID
		} else if isDanmakuVirtualID(vid) {
			a.jsonErr(w, http.StatusNotFound, "弹幕资源已过期，请重新搜索")
			return
		}
	}

	upstreamPath := "/api/v2/comment/" + url.PathEscape(upstreamID)
	var fallback *danmakuCachedResponse
	var lastErr error
	hadAny := false
	allEdgeOffline := true
	for _, src := range candidates {
		hadAny = true
		resp, err := a.fetchDanmakuUpstream(
			r.Context(), src, r.Method, upstreamPath, r.URL.RawQuery,
			nil, r.Header, true, danmakuProxyTimeout, routeCacheTTL(dmRouteCommentByID), dmRouteCommentByID,
		)
		if err != nil {
			lastErr = err
			if !errors.Is(err, errEdgeFullNodeUnavailable) {
				allEdgeOffline = false
			}
			continue
		}
		allEdgeOffline = false
		if resp.statusCode == http.StatusTooManyRequests || resp.statusCode >= 500 {
			continue
		}
		if len(candidates) == 1 || resp.statusCode == http.StatusNotModified || r.Method == http.MethodHead {
			a.writeDanmakuResponse(w, r, userID, resp)
			return
		}
		if resp.statusCode == http.StatusOK {
			if resp.contentEncoding != "" || !isDanmakuPayloadEmpty(dmRouteCommentByID, resp.contentType, resp.body) {
				a.writeDanmakuResponse(w, r, userID, resp)
				return
			}
			cp := resp
			fallback = &cp
			continue
		}
		if fallback == nil {
			cp := resp
			fallback = &cp
		}
	}
	if fallback != nil {
		a.writeDanmakuResponse(w, r, userID, *fallback)
		return
	}
	if hadAny && allEdgeOffline {
		a.jsonErr(w, http.StatusServiceUnavailable, "弹幕出口节点离线或不可用")
		return
	}
	if lastErr != nil && strings.Contains(lastErr.Error(), "size limit") {
		a.jsonErr(w, http.StatusBadGateway, "弹幕上游响应超出大小限制")
		return
	}
	if lastErr != nil && strings.Contains(lastErr.Error(), "content type") {
		a.jsonErr(w, http.StatusBadGateway, "弹幕上游返回了不支持的内容类型")
		return
	}
	a.jsonErr(w, http.StatusBadGateway, "弹幕上游连接失败")
}

func (a *App) handleDanmakuFailover(w http.ResponseWriter, r *http.Request, userID int64, sources []DanmakuSource, kind danmakuRouteKind, restPath string) {
	var reqBody []byte
	if r.Method == http.MethodPost {
		var bodyErrStatus int
		reqBody, bodyErrStatus = readDanmakuRequestBody(r)
		if bodyErrStatus != 0 {
			msg := "请求体读取失败"
			if bodyErrStatus == http.StatusRequestEntityTooLarge {
				msg = "弹幕请求体超出大小限制"
			}
			a.jsonErr(w, bodyErrStatus, msg)
			return
		}
	}
	var fallback *danmakuCachedResponse
	var lastErr error
	hadAny := false
	allEdgeOffline := true
	for _, src := range sources {
		hadAny = true
		resp, err := a.fetchDanmakuUpstream(
			r.Context(), src, r.Method, restPath, r.URL.RawQuery,
			reqBody, r.Header, true, danmakuProxyTimeout, routeCacheTTL(kind), kind,
		)
		if err != nil {
			lastErr = err
			if !errors.Is(err, errEdgeFullNodeUnavailable) {
				allEdgeOffline = false
			}
			continue
		}
		allEdgeOffline = false
		if resp.statusCode == http.StatusTooManyRequests || resp.statusCode >= 500 {
			continue
		}
		if len(sources) == 1 || resp.statusCode == http.StatusNotModified || r.Method == http.MethodHead {
			a.writeDanmakuResponse(w, r, userID, resp)
			return
		}
		if resp.statusCode == http.StatusOK {
			if resp.contentEncoding != "" || !isDanmakuPayloadEmpty(kind, resp.contentType, resp.body) {
				a.writeDanmakuResponse(w, r, userID, resp)
				return
			}
			cp := resp
			fallback = &cp
			continue
		}
		if fallback == nil {
			cp := resp
			fallback = &cp
		}
	}
	if fallback != nil {
		a.writeDanmakuResponse(w, r, userID, *fallback)
		return
	}
	if hadAny && allEdgeOffline {
		a.jsonErr(w, http.StatusServiceUnavailable, "弹幕出口节点离线或不可用")
		return
	}
	if lastErr != nil && strings.Contains(lastErr.Error(), "size limit") {
		a.jsonErr(w, http.StatusBadGateway, "弹幕上游响应超出大小限制")
		return
	}
	a.jsonErr(w, http.StatusBadGateway, "所有弹幕源均不可用")
}
