package v3

import (
	"strings"
	"sync"
	"time"
)

// copyBufPool reuses 32 KiB buffers for zero-copy streaming (OAI SSE & proxy responses)
// to minimize GC pressure and CPU overhead.
var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 32*1024)
		return &buf
	},
}

// isValidPoolName validates ^[a-zA-Z0-9_-]{1,32}$ without regexp overhead (0 allocs).
func isValidPoolName(s string) bool {
	n := len(s)
	if n == 0 || n > 32 {
		return false
	}
	for i := 0; i < n; i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// containsSearchBot checks common search crawler UAs without regexp compilation/backtracking.
func containsSearchBot(ua string) bool {
	if ua == "" {
		return false
	}
	lower := strings.ToLower(ua)
	return strings.Contains(lower, "googlebot") ||
		strings.Contains(lower, "bingbot") ||
		strings.Contains(lower, "baiduspider") ||
		strings.Contains(lower, "yandexbot")
}

type microCacheItem struct {
	payload   []byte
	expiresAt int64 // unix nanoseconds
}

// MicroCache stores pre-serialized JSON response bytes for short TTLs (e.g. 2-5s)
// so hot read endpoints skip both SQL and encoding/json reflection.
// Uses lazy eviction without background tickers (0% idle CPU).
type MicroCache struct {
	mu      sync.RWMutex
	ttl     time.Duration
	maxSize int
	items   map[string]microCacheItem
}

func NewMicroCache(ttl time.Duration, maxSize int) *MicroCache {
	if maxSize <= 0 {
		maxSize = 256
	}
	return &MicroCache{
		ttl:     ttl,
		maxSize: maxSize,
		items:   make(map[string]microCacheItem, maxSize),
	}
}

func (mc *MicroCache) Get(key string) ([]byte, bool) {
	if mc == nil || mc.ttl <= 0 {
		return nil, false
	}
	now := time.Now().UnixNano()
	mc.mu.RLock()
	item, ok := mc.items[key]
	mc.mu.RUnlock()
	if !ok || now > item.expiresAt {
		return nil, false
	}
	return item.payload, true
}

func (mc *MicroCache) Set(key string, payload []byte) {
	if mc == nil || mc.ttl <= 0 || len(payload) == 0 {
		return
	}
	now := time.Now().UnixNano()
	exp := now + mc.ttl.Nanoseconds()

	mc.mu.Lock()
	if len(mc.items) >= mc.maxSize {
		// Lazy sweep expired entries first; if still full, clear to bound memory in O(n)
		for k, v := range mc.items {
			if now > v.expiresAt {
				delete(mc.items, k)
			}
		}
		if len(mc.items) >= mc.maxSize {
			clear(mc.items)
		}
	}
	mc.items[key] = microCacheItem{
		payload:   payload,
		expiresAt: exp,
	}
	mc.mu.Unlock()
}

func (mc *MicroCache) DeletePrefix(prefix string) {
	if mc == nil || mc.ttl <= 0 {
		return
	}
	mc.mu.Lock()
	for k := range mc.items {
		if strings.HasPrefix(k, prefix) {
			delete(mc.items, k)
		}
	}
	mc.mu.Unlock()
}

func (mc *MicroCache) Delete(key string) {
	if mc == nil || mc.ttl <= 0 {
		return
	}
	mc.mu.Lock()
	delete(mc.items, key)
	mc.mu.Unlock()
}
