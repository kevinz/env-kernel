package cedarpolicy

import (
	"container/list"
	"fmt"
	"strings"
	"sync"
)

// DefaultCacheCapacity caps the number of compiled Evaluators retained in
// process memory on each Executor (keyed by LockedPolicyDigest).
const DefaultCacheCapacity = 256

type cacheEntry struct {
	digest string
	eval   *Evaluator
}

// EvaluatorCache is a thread-safe bounded LRU cache of compiled Cedar
// Evaluators keyed by expected SHA-256 policy digest.
type EvaluatorCache struct {
	mu       sync.Mutex
	capacity int
	items    map[string]*list.Element
	order    *list.List // front = most recently used
}

// NewEvaluatorCache creates a bounded LRU cache with at least capacity 1.
func NewEvaluatorCache(capacity int) *EvaluatorCache {
	if capacity < 1 {
		capacity = DefaultCacheCapacity
	}
	return &EvaluatorCache{
		capacity: capacity,
		items:    make(map[string]*list.Element, capacity),
		order:    list.New(),
	}
}

// DefaultCache is the shared process-local compiled policy cache.
var DefaultCache = NewEvaluatorCache(DefaultCacheCapacity)

// Len returns the number of cached Evaluators.
func (c *EvaluatorCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// GetOrCompile verifies that Digest(policySrc) == expectedDigest (fail-closed)
// before returning a cached or freshly compiled Evaluator.
func (c *EvaluatorCache) GetOrCompile(expectedDigest, policySrc string) (*Evaluator, error) {
	if strings.TrimSpace(expectedDigest) == "" {
		return nil, fmt.Errorf("cedarpolicy: expected policy digest is required")
	}
	actual := Digest(policySrc)
	if actual != expectedDigest {
		return nil, fmt.Errorf("cedarpolicy: compiled policy digest mismatch: got %s, want %s", actual, expectedDigest)
	}

	c.mu.Lock()
	if elem, ok := c.items[expectedDigest]; ok {
		c.order.MoveToFront(elem)
		ev := elem.Value.(*cacheEntry).eval
		c.mu.Unlock()
		return ev, nil
	}
	c.mu.Unlock()

	ev, err := NewEvaluator("compiled:"+expectedDigest, policySrc)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[expectedDigest]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*cacheEntry).eval, nil
	}
	if len(c.items) >= c.capacity {
		oldest := c.order.Back()
		if oldest != nil {
			c.order.Remove(oldest)
			delete(c.items, oldest.Value.(*cacheEntry).digest)
		}
	}
	elem := c.order.PushFront(&cacheEntry{digest: expectedDigest, eval: ev})
	c.items[expectedDigest] = elem
	return ev, nil
}

// EvaluateCompiled verifies the policy digest, fetches/compiles the Evaluator
// through DefaultCache, and evaluates the request.
func EvaluateCompiled(expectedDigest, policySrc string, in Input) (Result, error) {
	ev, err := DefaultCache.GetOrCompile(expectedDigest, policySrc)
	if err != nil {
		return Result{}, err
	}
	return ev.Evaluate(in)
}
