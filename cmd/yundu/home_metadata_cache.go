package main

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	minHomeMetadataCacheSec         = 30
	maxHomeMetadataCacheSec         = 600
	defaultHomeMetadataCacheSec     = 180
	homeMetadataCacheMaxGlobalBytes = 16 << 20 // 16 MiB hard global memory cap
	homeMetadataCacheMaxEntryBytes  = 2 << 20  // 2 MiB max single cached JSON response
	homeMetadataCacheMaxEntries     = 1024
)

func normalizeSiteHomeMetadataCacheSec(value int) (int, error) {
	if value < 0 || (value > 0 && value < minHomeMetadataCacheSec) || value > maxHomeMetadataCacheSec {
		return 0, fmt.Errorf("home_metadata_cache_sec must be 0 or between %d and %d", minHomeMetadataCacheSec, maxHomeMetadataCacheSec)
	}
	return value, nil
}

// isHomeMetadataCacheableRequest returns true strictly for read-only home and
// library metadata list endpoints whose responses change slowly and are the
// main source of peak-hour latency on large Emby libraries. Dynamic personal
// state such as Items/Resume, Shows/NextUp, PlaybackInfo, search queries, and
// any mutating requests are explicitly excluded.
func isHomeMetadataCacheableRequest(r *http.Request) bool {
	if r == nil || r.URL == nil || r.Method != http.MethodGet {
		return false
	}
	if strings.TrimSpace(r.Header.Get("Range")) != "" || strings.TrimSpace(r.Header.Get("Upgrade")) != "" {
		return false
	}
	for key := range r.URL.Query() {
		if strings.EqualFold(strings.TrimSpace(key), "SearchTerm") {
			return false
		}
	}
	p := normalizeEmbyRelativePath(r.URL.Path)
	switch p {
	case "/items/counts", "/genres", "/years", "/studios", "/tags", "/officialratings":
		return true
	}
	if strings.HasPrefix(p, "/users/") {
		rest := strings.TrimPrefix(p, "/users/")
		parts := strings.Split(rest, "/")
		if len(parts) == 2 && parts[0] != "" && parts[1] == "views" {
			return true
		}
		if len(parts) == 3 && parts[0] != "" && parts[1] == "items" && parts[2] == "latest" {
			return true
		}
		if len(parts) == 2 && parts[0] != "" && parts[1] == "items" {
			return isCacheableHomeLibraryShelfQuery(r)
		}
	}
	return false
}

// isCacheableHomeLibraryShelfQuery matches read-only TV/mobile home shelf
// requests like:
//   GET /Users/{uid}/Items?ParentId=<lib>&SortBy=DateLastContentAdded,DateCreated&Limit=10&StartIndex=0
// Dynamic filters (Filters, IsFavorite, IsPlayed, Ids, ListItemIds, SearchTerm,
// SortBy=DatePlayed/Random) and virtual switch/profile libraries are strictly excluded.
func isCacheableHomeLibraryShelfQuery(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	parentID := strings.TrimSpace(queryParamCaseInsensitive(r, "ParentId"))
	if parentID == "" || isShareSwitchAnyVirtualID(parentID) || isShareProfileAnyVirtualID(parentID) {
		return false
	}
	for _, blockedKey := range []string{"Filters", "Ids", "ListItemIds", "IsFavorite", "IsPlayed", "SearchTerm", "NameStartsWith", "NameStartsWithOrGreater"} {
		if strings.TrimSpace(queryParamCaseInsensitive(r, blockedKey)) != "" {
			return false
		}
	}
	startIdx := strings.TrimSpace(queryParamCaseInsensitive(r, "StartIndex"))
	if startIdx != "" && startIdx != "0" {
		return false
	}
	rawLimit := strings.TrimSpace(queryParamCaseInsensitive(r, "Limit"))
	if rawLimit == "" {
		return false
	}
	lim, err := strconv.Atoi(rawLimit)
	if err != nil || lim <= 0 || lim > 30 {
		return false
	}
	sortBy := strings.TrimSpace(queryParamCaseInsensitive(r, "SortBy"))
	if sortBy == "" {
		return false
	}
	firstSort := strings.ToLower(strings.TrimSpace(strings.Split(sortBy, ",")[0]))
	return firstSort == "datelastcontentadded" || firstSort == "datecreated"
}

func homeMetadataAcceptsGzip(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, token := range strings.Split(strings.ToLower(r.Header.Get("Accept-Encoding")), ",") {
		parts := strings.Split(token, ";")
		name := strings.TrimSpace(parts[0])
		if name != "gzip" {
			continue
		}
		qAllowed := true
		for _, param := range parts[1:] {
			k, v, ok := strings.Cut(param, "=")
			if ok && strings.TrimSpace(k) == "q" {
				if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
					qAllowed = false
				}
			}
		}
		if qAllowed {
			return true
		}
	}
	return false
}

func homeMetadataCanonicalQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return rawQuery
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		lower := strings.ToLower(strings.TrimSpace(k))
		if lower == "api_key" || lower == "x-emby-token" || lower == "x-mediabrowser-token" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		vals := append([]string(nil), values[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(url.QueryEscape(k))
			b.WriteByte('=')
			b.WriteString(url.QueryEscape(v))
		}
	}
	return b.String()
}

func homeMetadataRequestAuthScope(r *http.Request) string {
	if r == nil {
		return ""
	}
	for _, h := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	if r.URL != nil {
		q := r.URL.Query()
		for _, k := range []string{"api_key", "X-Emby-Token", "X-MediaBrowser-Token"} {
			if v := strings.TrimSpace(q.Get(k)); v != "" {
				return v
			}
		}
	}
	if auth := strings.TrimSpace(r.Header.Get("X-Emby-Authorization")); auth != "" {
		if tok := homeMetadataExtractEmbyAuthToken(auth); tok != "" {
			return tok
		}
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if tok := homeMetadataExtractEmbyAuthToken(auth); tok != "" {
			return tok
		}
	}
	return ""
}

func homeMetadataExtractEmbyAuthToken(header string) string {
	idx := strings.IndexAny(header, " \t")
	if idx <= 0 {
		return ""
	}
	attrs, ok := parseEmbyAuthorizationAttributes(header, idx+1)
	if !ok {
		return ""
	}
	for _, attr := range attrs {
		if strings.EqualFold(attr.name, "Token") {
			return strings.TrimSpace(header[attr.valueStart:attr.valueEnd])
		}
	}
	return ""
}

func buildHomeMetadataCacheKey(
	siteID int64,
	ingressPrefix string,
	routeUserID int64,
	shareUserID int64,
	upstreamUID string,
	viewFlags string,
	r *http.Request,
) string {
	if siteID <= 0 || r == nil || r.URL == nil {
		return ""
	}
	var scope string
	if shareUserID > 0 {
		scope = fmt.Sprintf("share:%d:route:%d:up:%s", shareUserID, routeUserID, strings.TrimSpace(upstreamUID))
	} else {
		rawTok := homeMetadataRequestAuthScope(r)
		if rawTok == "" {
			// Do not cache unauthenticated user-scoped endpoints or share between anonymous callers.
			return ""
		}
		sum := sha256.Sum256([]byte(rawTok))
		scope = "direct:" + hex.EncodeToString(sum[:16])
	}
	normPath := normalizeEmbyRelativePath(r.URL.Path)
	canonQuery := homeMetadataCanonicalQuery(r.URL.RawQuery)
	gzipFlag := "0"
	if homeMetadataAcceptsGzip(r) {
		gzipFlag = "1"
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	sum := sha256.Sum256([]byte(
		strconv.FormatInt(siteID, 10) + "\x00" +
			ingressPrefix + "\x00" +
			scope + "\x00" +
			viewFlags + "\x00" +
			normPath + "\x00" +
			canonQuery + "\x00" +
			gzipFlag + "\x00" +
			origin,
	))
	return hex.EncodeToString(sum[:])
}

type homeMetadataCacheEntry struct {
	key                      string
	siteID                   int64
	contentType              string
	contentEncoding          string
	accessControlAllowOrigin string
	accessControlAllowCreds  string
	accessControlExposeHdrs  string
	vary                     string
	body                     []byte
	expiresAt                time.Time
}

// homeMetadataCache is a bounded in-memory LRU cache shared across sites.
// It uses zero disk I/O and runs zero background goroutines or polling.
type homeMetadataCache struct {
	mu         sync.Mutex
	maxBytes   int64
	maxEntries int
	totalBytes int64
	lru        *list.List
	items      map[string]*list.Element
}

func newHomeMetadataCache(maxBytes int64, maxEntries int) *homeMetadataCache {
	if maxBytes <= 0 {
		maxBytes = homeMetadataCacheMaxGlobalBytes
	}
	if maxEntries <= 0 {
		maxEntries = homeMetadataCacheMaxEntries
	}
	return &homeMetadataCache{
		maxBytes:   maxBytes,
		maxEntries: maxEntries,
		lru:        list.New(),
		items:      make(map[string]*list.Element),
	}
}

func (c *homeMetadataCache) get(key string, now time.Time) (homeMetadataCacheEntry, bool) {
	if c == nil || key == "" {
		return homeMetadataCacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return homeMetadataCacheEntry{}, false
	}
	entry := el.Value.(*homeMetadataCacheEntry)
	if !now.Before(entry.expiresAt) {
		c.removeElementLocked(el)
		return homeMetadataCacheEntry{}, false
	}
	c.lru.MoveToFront(el)
	return *entry, true
}

func (c *homeMetadataCache) put(entry homeMetadataCacheEntry) {
	if c == nil || entry.key == "" || len(entry.body) == 0 || int64(len(entry.body)) > homeMetadataCacheMaxEntryBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if int64(len(entry.body)) > c.maxBytes {
		return
	}
	if existing, ok := c.items[entry.key]; ok {
		c.removeElementLocked(existing)
	}
	copied := entry
	copied.body = append([]byte(nil), entry.body...)
	el := c.lru.PushFront(&copied)
	c.items[copied.key] = el
	c.totalBytes += int64(len(copied.body))

	for (c.totalBytes > c.maxBytes || c.lru.Len() > c.maxEntries) && c.lru.Len() > 0 {
		oldest := c.lru.Back()
		if oldest == nil {
			break
		}
		c.removeElementLocked(oldest)
	}
}

func (c *homeMetadataCache) removeElementLocked(el *list.Element) {
	if el == nil {
		return
	}
	entry := el.Value.(*homeMetadataCacheEntry)
	delete(c.items, entry.key)
	c.lru.Remove(el)
	c.totalBytes -= int64(len(entry.body))
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

func (c *homeMetadataCache) invalidateSite(siteID int64) {
	if c == nil || siteID <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		if el.Value.(*homeMetadataCacheEntry).siteID == siteID {
			c.removeElementLocked(el)
		}
		el = next
	}
}

func (c *homeMetadataCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.Init()
	c.items = make(map[string]*list.Element)
	c.totalBytes = 0
}

func (c *homeMetadataCache) stats() (entries int, totalBytes int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len(), c.totalBytes
}

func serveHomeMetadataCacheHit(w http.ResponseWriter, entry homeMetadataCacheEntry) {
	h := w.Header()
	if entry.contentType != "" {
		h.Set("Content-Type", entry.contentType)
	} else {
		h.Set("Content-Type", "application/json; charset=utf-8")
	}
	if entry.contentEncoding != "" {
		h.Set("Content-Encoding", entry.contentEncoding)
	}
	if entry.accessControlAllowOrigin != "" {
		h.Set("Access-Control-Allow-Origin", entry.accessControlAllowOrigin)
	}
	if entry.accessControlAllowCreds != "" {
		h.Set("Access-Control-Allow-Credentials", entry.accessControlAllowCreds)
	}
	if entry.accessControlExposeHdrs != "" {
		h.Set("Access-Control-Expose-Headers", entry.accessControlExposeHdrs)
	}
	if entry.vary != "" {
		h.Set("Vary", entry.vary)
	}
	h.Set("Content-Length", strconv.Itoa(len(entry.body)))
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Yundu-Meta-Cache", "HIT")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(entry.body)
}

type homeMetadataCaptureWriter struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
	capture     bool
	overflowed  bool
	buf         bytes.Buffer
	maxBytes    int
}

func newHomeMetadataCaptureWriter(w http.ResponseWriter) *homeMetadataCaptureWriter {
	return &homeMetadataCaptureWriter{
		ResponseWriter: w,
		maxBytes:       homeMetadataCacheMaxEntryBytes,
	}
}

func (w *homeMetadataCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *homeMetadataCaptureWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.statusCode = code
	h := w.Header()
	ct := strings.ToLower(strings.TrimSpace(h.Get("Content-Type")))
	ce := strings.ToLower(strings.TrimSpace(h.Get("Content-Encoding")))
	if code == http.StatusOK && strings.Contains(ct, "application/json") && (ce == "" || ce == "gzip") {
		w.capture = true
	}
	h.Set("X-Yundu-Meta-Cache", "MISS")
	w.ResponseWriter.WriteHeader(code)
}

func (w *homeMetadataCaptureWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.capture && !w.overflowed {
		if w.buf.Len()+len(p) <= w.maxBytes {
			_, _ = w.buf.Write(p)
		} else {
			w.overflowed = true
			w.buf.Reset()
		}
	}
	return w.ResponseWriter.Write(p)
}

func (w *homeMetadataCaptureWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *homeMetadataCaptureWriter) commit(cache *homeMetadataCache, siteID int64, key string, ttl time.Duration, now time.Time) {
	if cache == nil || !w.capture || w.overflowed || w.statusCode != http.StatusOK || w.buf.Len() == 0 || ttl <= 0 {
		return
	}
	h := w.Header()
	cache.put(homeMetadataCacheEntry{
		key:                      key,
		siteID:                   siteID,
		contentType:              strings.TrimSpace(h.Get("Content-Type")),
		contentEncoding:          strings.TrimSpace(h.Get("Content-Encoding")),
		accessControlAllowOrigin: strings.TrimSpace(h.Get("Access-Control-Allow-Origin")),
		accessControlAllowCreds:  strings.TrimSpace(h.Get("Access-Control-Allow-Credentials")),
		accessControlExposeHdrs:  strings.TrimSpace(h.Get("Access-Control-Expose-Headers")),
		vary:                     strings.TrimSpace(h.Get("Vary")),
		body:                     w.buf.Bytes(),
		expiresAt:                now.Add(ttl),
	})
}
