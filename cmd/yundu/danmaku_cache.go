package main

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	danmakuCacheMaxBytes  int64 = 32 << 20 // 32 MiB hard total cap
	danmakuCacheMaxItem   int64 = 8 << 20  // 8 MiB single item cap
	danmakuCacheMaxItems        = 4096

	danmakuTTLSearch  = 15 * time.Minute
	danmakuTTLBangumi = 1 * time.Hour
	danmakuTTLComment = 6 * time.Hour
)

type danmakuCachedResponse struct {
	statusCode      int
	contentType     string
	contentEncoding string
	contentLength   int64
	etag            string
	cacheControl    string
	lastModified    string
	vary            string
	body            []byte
	size            int64
}

type danmakuCacheEntry struct {
	key      string
	sourceID int64
	expires  time.Time
	value    danmakuCachedResponse
}

type danmakuFlight struct {
	done chan struct{}
	resp danmakuCachedResponse
	err  error
}

type danmakuResponseCache struct {
	mu       sync.Mutex
	maxBytes int64
	maxItem  int64
	maxItems int
	curBytes int64
	entries  map[string]*list.Element
	lru      *list.List
	flights  map[string]*danmakuFlight
}

func newDanmakuResponseCache() *danmakuResponseCache {
	return &danmakuResponseCache{
		maxBytes: danmakuCacheMaxBytes,
		maxItem:  danmakuCacheMaxItem,
		maxItems: danmakuCacheMaxItems,
		entries:  make(map[string]*list.Element),
		lru:      list.New(),
		flights:  make(map[string]*danmakuFlight),
	}
}

func danmakuCacheKey(sourceID int64, method, path, rawQuery string, body []byte, acceptEncoding string) string {
	bodySum := ""
	if len(body) > 0 {
		h := sha256.Sum256(body)
		bodySum = hex.EncodeToString(h[:])
	}
	var b strings.Builder
	b.Grow(64 + len(path) + len(rawQuery) + len(bodySum) + len(acceptEncoding))
	b.WriteString(strconv.FormatInt(sourceID, 10))
	b.WriteByte('|')
	b.WriteString(method)
	b.WriteByte('|')
	b.WriteString(path)
	b.WriteByte('|')
	b.WriteString(rawQuery)
	b.WriteByte('|')
	b.WriteString(bodySum)
	b.WriteByte('|')
	b.WriteString(strings.ToLower(strings.TrimSpace(acceptEncoding)))
	return b.String()
}

func (c *danmakuResponseCache) get(key string, now time.Time) (danmakuCachedResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return danmakuCachedResponse{}, false
	}
	entry := elem.Value.(*danmakuCacheEntry)
	if !now.Before(entry.expires) {
		c.removeElementLocked(elem)
		return danmakuCachedResponse{}, false
	}
	c.lru.MoveToFront(elem)
	return entry.value, true
}

func (c *danmakuResponseCache) set(key string, sourceID int64, value danmakuCachedResponse, ttl time.Duration, now time.Time) {
	if ttl <= 0 || value.statusCode != 200 || len(value.body) == 0 {
		return
	}
	itemSize := int64(len(value.body))
	if itemSize > c.maxItem {
		return
	}
	bodyCopy := make([]byte, len(value.body))
	copy(bodyCopy, value.body)
	value.body = bodyCopy
	value.size = itemSize

	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries[key]; ok {
		c.removeElementLocked(existing)
	}
	for c.curBytes+itemSize > c.maxBytes || c.lru.Len() >= c.maxItems {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeElementLocked(back)
	}
	entry := &danmakuCacheEntry{
		key:      key,
		sourceID: sourceID,
		expires:  now.Add(ttl),
		value:    value,
	}
	elem := c.lru.PushFront(entry)
	c.entries[key] = elem
	c.curBytes += itemSize
}

func (c *danmakuResponseCache) removeElementLocked(elem *list.Element) {
	entry := elem.Value.(*danmakuCacheEntry)
	delete(c.entries, entry.key)
	c.lru.Remove(elem)
	c.curBytes -= entry.value.size
	if c.curBytes < 0 {
		c.curBytes = 0
	}
}

func (c *danmakuResponseCache) invalidateSource(sourceID int64) {
	if c == nil || sourceID <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var next *list.Element
	for elem := c.lru.Front(); elem != nil; elem = next {
		next = elem.Next()
		entry := elem.Value.(*danmakuCacheEntry)
		if entry.sourceID == sourceID {
			c.removeElementLocked(elem)
		}
	}
}

// do executes fn with SingleFlight coalescing and caches valid responses when
// shouldCache returns true. A caller's context cancellation only unblocks that
// caller without poisoning concurrent waiters; the underlying fetch runs under
// a bounded detached timeout.
func (c *danmakuResponseCache) do(
	ctx context.Context,
	key string,
	sourceID int64,
	ttl time.Duration,
	fetchTimeout time.Duration,
	shouldCache func(danmakuCachedResponse) bool,
	fn func(context.Context) (danmakuCachedResponse, error),
) (danmakuCachedResponse, bool, error) {
	now := time.Now()
	if ttl > 0 {
		if cached, ok := c.get(key, now); ok {
			return cached, true, nil
		}
	}

	c.mu.Lock()
	if ttl > 0 {
		if elem, ok := c.entries[key]; ok {
			entry := elem.Value.(*danmakuCacheEntry)
			if now.Before(entry.expires) {
				c.lru.MoveToFront(elem)
				resp := entry.value
				c.mu.Unlock()
				return resp, true, nil
			}
			c.removeElementLocked(elem)
		}
	}
	if existing, ok := c.flights[key]; ok {
		c.mu.Unlock()
		select {
		case <-existing.done:
			return existing.resp, false, existing.err
		case <-ctx.Done():
			return danmakuCachedResponse{}, false, ctx.Err()
		}
	}
	flight := &danmakuFlight{done: make(chan struct{})}
	c.flights[key] = flight
	c.mu.Unlock()

	if fetchTimeout <= 0 {
		fetchTimeout = danmakuProxyTimeout
	}
	go func() {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fetchTimeout)
		defer cancel()
		resp, err := fn(fetchCtx)
		if err == nil && ttl > 0 && (shouldCache == nil || shouldCache(resp)) {
			c.set(key, sourceID, resp, ttl, time.Now())
		}
		c.mu.Lock()
		flight.resp = resp
		flight.err = err
		delete(c.flights, key)
		close(flight.done)
		c.mu.Unlock()
	}()

	select {
	case <-flight.done:
		return flight.resp, false, flight.err
	case <-ctx.Done():
		return danmakuCachedResponse{}, false, ctx.Err()
	}
}
