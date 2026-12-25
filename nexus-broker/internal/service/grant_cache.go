package service

import (
	"container/list"
	"sync"
	"time"

	"github.com/google/uuid"
)

// defaultGrantCacheEntries bounds the in-process cache of tokens minted for a
// subject. Each entry is one token response.
const defaultGrantCacheEntries = 10000

// grantCache keeps tokens minted per (connection, subject) for jwt_bearer and
// token_exchange connections, so a caller asking again for the same subject
// is not a new grant each time. It is bounded (least recently used goes
// first) and in-process: each broker replica mints its own. An entry is
// served until its stale time (the token's expiry less a skew); the token's
// real expiry is what the caller is told.
//
// The cache is consulted only after the connection's status and owner are
// checked, so a revoked or inactive connection is refused even while one of
// its tokens is cached; revocation also drops the connection's entries.
//
// A nil *grantCache caches nothing.
type grantCache struct {
	mu     sync.Mutex
	max    int
	lru    *list.List // of *grantCacheEntry, most recently used at the front
	items  map[grantCacheKey]*list.Element
	byConn map[uuid.UUID]map[string]struct{}
}

type grantCacheKey struct {
	conn uuid.UUID
	key  string
}

type grantCacheEntry struct {
	id        grantCacheKey
	tokens    map[string]interface{}
	expiresAt time.Time
	staleAt   time.Time
}

func newGrantCache(max int) *grantCache {
	if max <= 0 {
		max = defaultGrantCacheEntries
	}
	return &grantCache{
		max:    max,
		lru:    list.New(),
		items:  make(map[grantCacheKey]*list.Element),
		byConn: make(map[uuid.UUID]map[string]struct{}),
	}
}

func copyTokens(tokens map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(tokens))
	for k, v := range tokens {
		out[k] = v
	}
	return out
}

// get returns a copy of the cached token response and its expiry, while the
// entry is fresh at now. A stale entry is removed.
func (c *grantCache) get(conn uuid.UUID, key string, now time.Time) (map[string]interface{}, time.Time, bool) {
	if c == nil {
		return nil, time.Time{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[grantCacheKey{conn, key}]
	if !ok {
		return nil, time.Time{}, false
	}
	entry := el.Value.(*grantCacheEntry)
	if !now.Before(entry.staleAt) {
		c.remove(el)
		return nil, time.Time{}, false
	}
	c.lru.MoveToFront(el)
	return copyTokens(entry.tokens), entry.expiresAt, true
}

// put caches a token response until staleAt. Nothing is cached when staleAt
// is not after now (a token too short-lived to reuse).
func (c *grantCache) put(conn uuid.UUID, key string, tokens map[string]interface{}, expiresAt, staleAt time.Time) {
	if c == nil || !staleAt.After(time.Now()) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	id := grantCacheKey{conn, key}
	if el, ok := c.items[id]; ok {
		c.remove(el)
	}
	el := c.lru.PushFront(&grantCacheEntry{id: id, tokens: copyTokens(tokens), expiresAt: expiresAt, staleAt: staleAt})
	c.items[id] = el
	if c.byConn[conn] == nil {
		c.byConn[conn] = make(map[string]struct{})
	}
	c.byConn[conn][key] = struct{}{}
	for c.lru.Len() > c.max {
		c.remove(c.lru.Back())
	}
}

// dropConnection forgets every token cached for a connection.
func (c *grantCache) dropConnection(conn uuid.UUID) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.byConn[conn] {
		if el, ok := c.items[grantCacheKey{conn, key}]; ok {
			c.remove(el)
		}
	}
	delete(c.byConn, conn)
}

func (c *grantCache) remove(el *list.Element) {
	entry := c.lru.Remove(el).(*grantCacheEntry)
	delete(c.items, entry.id)
	if keys := c.byConn[entry.id.conn]; keys != nil {
		delete(keys, entry.id.key)
		if len(keys) == 0 {
			delete(c.byConn, entry.id.conn)
		}
	}
}

func (c *grantCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len()
}

// connectionEntries counts the entries cached for a connection.
func (c *grantCache) connectionEntries(conn uuid.UUID) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.byConn[conn])
}
