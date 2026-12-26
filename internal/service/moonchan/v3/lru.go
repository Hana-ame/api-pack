package v3

import (
	"container/list"
	"sync"
)

type recentEntry struct {
	tid uint64
}

// RecentCache is a concurrency-safe LRU cache for recently reacted thread IDs.
type RecentCache struct {
	mu       sync.RWMutex
	capacity int
	order    *list.List
	index    map[uint64]*list.Element
}

func NewRecentCache(capacity int) *RecentCache {
	if capacity <= 0 {
		capacity = MaxRecentCapacity
	}
	return &RecentCache{
		capacity: capacity,
		order:    list.New(),
		index:    make(map[uint64]*list.Element, capacity),
	}
}

func (rc *RecentCache) Touch(tid uint64) {
	rc.mu.Lock()
	defer rc.mu.Unlock()

	if elem, ok := rc.index[tid]; ok {
		rc.order.MoveToFront(elem)
		return
	}

	if rc.order.Len() >= rc.capacity {
		if back := rc.order.Back(); back != nil {
			rc.order.Remove(back)
			delete(rc.index, back.Value.(*recentEntry).tid)
		}
	}

	elem := rc.order.PushFront(&recentEntry{tid: tid})
	rc.index[tid] = elem
}

func (rc *RecentCache) Delete(tid uint64) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()

	elem, ok := rc.index[tid]
	if !ok {
		return false
	}
	rc.order.Remove(elem)
	delete(rc.index, tid)
	return true
}

func (rc *RecentCache) List(limit int) []uint64 {
	rc.mu.RLock()
	defer rc.mu.RUnlock()

	n := rc.order.Len()
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]uint64, 0, n)
	for e := rc.order.Front(); e != nil && len(out) < n; e = e.Next() {
		out = append(out, e.Value.(*recentEntry).tid)
	}
	return out
}
