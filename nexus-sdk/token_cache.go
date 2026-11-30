package oauthsdk

import (
	"sync"
	"time"
)

// CachedToken holds a resolved token with its expiration metadata.
type CachedToken struct {
	AccessToken string
	TokenType   string
	ExpiresAt   time.Time

	// HeaderName is the HTTP header to set (e.g., "Authorization", "X-API-Key").
	// Defaults to "Authorization" for OAuth2 strategies.
	HeaderName string

	// ValuePrefix is prepended to the token value (e.g., "Bearer ").
	// Empty string for raw API-key strategies.
	ValuePrefix string
}

// TokenCache is a thread-safe, TTL-aware in-memory cache for resolved tokens.
// It is keyed by workspace+provider pairs and automatically evicts expired entries.
type TokenCache struct {
	mu      sync.RWMutex
	entries map[string]CachedToken
	buffer  time.Duration // safety buffer before actual expiry
}

// NewTokenCache creates a new TokenCache.
// buffer is the safety margin subtracted from the expiry time (e.g., 30s)
// so the caller re-fetches slightly before the token actually expires.
func NewTokenCache(buffer time.Duration) *TokenCache {
	if buffer <= 0 {
		buffer = 30 * time.Second
	}
	return &TokenCache{
		entries: make(map[string]CachedToken),
		buffer:  buffer,
	}
}

// cacheKey gives each account its own entry, so a token for one account is
// never handed out for another. Without an account the key is what it always
// was: the default account's token.
func cacheKey(workspaceID, provider, account string) string {
	key := workspaceID + ":" + provider
	if account != "" {
		key += "\x00" + account
	}
	return key
}

// Get returns a cached token if it exists and has not expired.
// Returns nil if the token is missing or stale.
func (tc *TokenCache) Get(workspaceID, provider string) *CachedToken {
	return tc.GetForAccount(workspaceID, provider, "")
}

// GetForAccount is Get for one of the workspace's accounts with the provider
// ("" for the default account).
func (tc *TokenCache) GetForAccount(workspaceID, provider, account string) *CachedToken {
	tc.mu.RLock()
	entry, ok := tc.entries[cacheKey(workspaceID, provider, account)]
	tc.mu.RUnlock()
	if !ok {
		return nil
	}
	if time.Now().After(entry.ExpiresAt.Add(-tc.buffer)) {
		// Token is expired or within the safety buffer — evict and return nil.
		tc.DeleteForAccount(workspaceID, provider, account)
		return nil
	}
	return &entry
}

// Set stores a token in the cache.
func (tc *TokenCache) Set(workspaceID, provider string, token CachedToken) {
	tc.SetForAccount(workspaceID, provider, "", token)
}

// SetForAccount stores a token for one account.
func (tc *TokenCache) SetForAccount(workspaceID, provider, account string, token CachedToken) {
	tc.mu.Lock()
	tc.entries[cacheKey(workspaceID, provider, account)] = token
	tc.mu.Unlock()
}

// Delete removes a cached token.
func (tc *TokenCache) Delete(workspaceID, provider string) {
	tc.DeleteForAccount(workspaceID, provider, "")
}

// DeleteForAccount removes one account's cached token.
func (tc *TokenCache) DeleteForAccount(workspaceID, provider, account string) {
	tc.mu.Lock()
	delete(tc.entries, cacheKey(workspaceID, provider, account))
	tc.mu.Unlock()
}
