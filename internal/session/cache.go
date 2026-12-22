package session

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	redis "github.com/redis/go-redis/v9"
)

const clientElicitationPrefix = "clientelicitation:"

const userTokenFieldPrefix = "token:"

// Cache implements a cache
type Cache struct {
	inmemory *sync.Map
	innerMu  sync.Mutex // serializes copy-on-write mutations on inner map[string]string values
	// expiries holds the in-memory expiry timer per key, guarded by innerMu;
	// mirrors Redis key TTLs so entries go when the gateway session ends
	expiries      map[string]*time.Timer
	extClient     *redis.Client
	encryptionKey []byte
}

// expireLocked sets the in-memory key's expiry to ttl from now, replacing
// any earlier one, like Redis EXPIRE. ttl <= 0 keeps the current expiry.
// callers hold innerMu.
func (c *Cache) expireLocked(key string, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	if old, ok := c.expiries[key]; ok {
		old.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(ttl, func() {
		c.innerMu.Lock()
		defer c.innerMu.Unlock()
		// a refreshed or deleted key has moved on to another timer
		if c.expiries[key] != timer {
			return
		}
		delete(c.expiries, key)
		c.inmemory.Delete(key)
	})
	c.expiries[key] = timer
}

// persistLocked clears the in-memory key's expiry, like Redis PERSIST.
// callers hold innerMu.
func (c *Cache) persistLocked(key string) {
	if timer, ok := c.expiries[key]; ok {
		timer.Stop()
		delete(c.expiries, key)
	}
}

// forgetLocked drops the in-memory key and its expiry. callers hold innerMu.
func (c *Cache) forgetLocked(key string) {
	c.persistLocked(key)
	c.inmemory.Delete(key)
}

// KeyExists checks if a key exists in the cache
func (c *Cache) KeyExists(ctx context.Context, key string) (bool, error) {
	if c.inmemory != nil {
		_, ok := c.inmemory.Load(key)
		return ok, nil
	}
	count, err := c.extClient.Exists(ctx, key).Result()
	if err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}
	return false, nil

}

// GetSession returns a session from the cache
func (c *Cache) GetSession(ctx context.Context, key string) (map[string]string, error) {
	if c.inmemory != nil {
		val, ok := c.inmemory.Load(key)
		if ok {
			return val.(map[string]string), nil
		}
		return map[string]string{}, nil
	}
	return c.extClient.HGetAll(ctx, key).Result()
}

// DeleteSessions deletes sessions and associated metadata from the cache
func (c *Cache) DeleteSessions(ctx context.Context, key ...string) error {
	if c.inmemory != nil {
		c.innerMu.Lock()
		defer c.innerMu.Unlock()
		for _, k := range key {
			c.forgetLocked(k)
			c.forgetLocked(clientElicitationPrefix + k)
		}
		return nil
	}
	allKeys := make([]string, 0, len(key)*2)
	for _, k := range key {
		allKeys = append(allKeys, k, clientElicitationPrefix+k)
	}
	return c.extClient.Del(ctx, allKeys...).Err()
}

// AddSession will add a session under the key. If the key exists it will append that session.
// ttl sets the expiry on the hash key; pass 0 to keep the current expiry.
func (c *Cache) AddSession(ctx context.Context, key, mcpServerID, mcpSession string, ttl time.Duration) (bool, error) {
	if c.inmemory != nil {
		c.innerMu.Lock()
		defer c.innerMu.Unlock()
		var existing map[string]string
		if val, ok := c.inmemory.Load(key); ok {
			existing = val.(map[string]string)
		}
		next := maps.Clone(existing)
		if next == nil {
			next = map[string]string{}
		}
		next[mcpServerID] = mcpSession
		c.inmemory.Store(key, next)
		c.expireLocked(key, ttl)
		return true, nil
	}
	pipe := c.extClient.Pipeline()
	pipe.HSet(ctx, key, mcpServerID, mcpSession)
	if ttl > 0 {
		pipe.Expire(ctx, key, ttl)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// RemoveServerSession remove specific server session form cache
func (c *Cache) RemoveServerSession(ctx context.Context, key, mcpServerID string) error {
	if c.inmemory != nil {
		c.innerMu.Lock()
		defer c.innerMu.Unlock()
		val, ok := c.inmemory.Load(key)
		if !ok {
			return nil
		}
		existing := val.(map[string]string)
		next := maps.Clone(existing)
		delete(next, mcpServerID)
		c.inmemory.Store(key, next)
		return nil
	}
	return c.extClient.HDel(ctx, key, mcpServerID).Err()
}

// removeServerSessionIfScript deletes a hash field only while it holds the
// expected value, so a concurrent replacement is never removed.
var removeServerSessionIfScript = redis.NewScript(`
if redis.call("HGET", KEYS[1], ARGV[1]) == ARGV[2] then
	return redis.call("HDEL", KEYS[1], ARGV[1])
end
return 0
`)

// RemoveServerSessionIf removes the server session only if it is still
// mcpSession. reports whether it was removed.
func (c *Cache) RemoveServerSessionIf(ctx context.Context, key, mcpServerID, mcpSession string) (bool, error) {
	if c.inmemory != nil {
		c.innerMu.Lock()
		defer c.innerMu.Unlock()
		val, ok := c.inmemory.Load(key)
		if !ok {
			return false, nil
		}
		existing := val.(map[string]string)
		if current, ok := existing[mcpServerID]; !ok || current != mcpSession {
			return false, nil
		}
		next := maps.Clone(existing)
		delete(next, mcpServerID)
		c.inmemory.Store(key, next)
		return true, nil
	}
	n, err := removeServerSessionIfScript.Run(ctx, c.extClient, []string{key}, mcpServerID, mcpSession).Int()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// SetClientElicitation records that the client for this gateway session supports elicitation.
// ttl sets the key expiry; pass 0 for no expiry, which also clears any
// earlier one (a plain Redis SET).
func (c *Cache) SetClientElicitation(ctx context.Context, gatewaySessionID string, ttl time.Duration) error {
	key := clientElicitationPrefix + gatewaySessionID
	if c.inmemory != nil {
		c.innerMu.Lock()
		defer c.innerMu.Unlock()
		c.inmemory.Store(key, true)
		if ttl > 0 {
			c.expireLocked(key, ttl)
		} else {
			c.persistLocked(key)
		}
		return nil
	}
	return c.extClient.Set(ctx, key, "1", ttl).Err()
}

// GetClientElicitation returns whether the client for this gateway session supports elicitation
func (c *Cache) GetClientElicitation(ctx context.Context, gatewaySessionID string) (bool, error) {
	key := clientElicitationPrefix + gatewaySessionID
	if c.inmemory != nil {
		_, ok := c.inmemory.Load(key)
		return ok, nil
	}
	val, err := c.extClient.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return val == "1", nil
}

// SetUserToken stores a per-user upstream token in the session hash.
// ttl sets the expiry on the hash key; pass 0 to keep the current expiry.
func (c *Cache) SetUserToken(ctx context.Context, sessionID, serverName, token string, ttl time.Duration) error {
	field := userTokenFieldPrefix + serverName
	if c.inmemory != nil {
		c.innerMu.Lock()
		defer c.innerMu.Unlock()
		var existing map[string]string
		if val, ok := c.inmemory.Load(sessionID); ok {
			existing = val.(map[string]string)
		}
		next := maps.Clone(existing)
		if next == nil {
			next = map[string]string{}
		}
		next[field] = token
		c.inmemory.Store(sessionID, next)
		c.expireLocked(sessionID, ttl)
		return nil
	}
	value := token
	if c.encryptionKey != nil {
		encrypted, err := encrypt(c.encryptionKey, token)
		if err != nil {
			return fmt.Errorf("encrypting user token: %w", err)
		}
		value = encrypted
	}
	pipe := c.extClient.Pipeline()
	pipe.HSet(ctx, sessionID, field, value)
	if ttl > 0 {
		pipe.Expire(ctx, sessionID, ttl)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	return nil
}

// GetUserToken retrieves a cached upstream token. Returns ("", false, nil) on miss.
// JWT tokens are checked for expiry; expired tokens are deleted and treated as a miss.
func (c *Cache) GetUserToken(ctx context.Context, sessionID, serverName string) (string, bool, error) {
	field := userTokenFieldPrefix + serverName
	if c.inmemory != nil {
		c.innerMu.Lock()
		defer c.innerMu.Unlock()
		val, ok := c.inmemory.Load(sessionID)
		if !ok {
			return "", false, nil
		}
		m := val.(map[string]string)
		token, ok := m[field]
		if !ok {
			return "", false, nil
		}
		if checkUpstreamJWTExpiry(token) {
			next := maps.Clone(m)
			delete(next, field)
			c.inmemory.Store(sessionID, next)
			return "", false, nil
		}
		return token, true, nil
	}
	raw, err := c.extClient.HGet(ctx, sessionID, field).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	token := raw
	if c.encryptionKey != nil {
		decrypted, err := decrypt(c.encryptionKey, raw)
		if err != nil {
			return "", false, fmt.Errorf("decrypting user token: %w", err)
		}
		token = decrypted
	}
	if checkUpstreamJWTExpiry(token) {
		_ = c.DeleteUserToken(ctx, sessionID, serverName)
		return "", false, nil
	}
	return token, true, nil
}

// DeleteUserToken removes a cached upstream token for the given session and server.
func (c *Cache) DeleteUserToken(ctx context.Context, sessionID, serverName string) error {
	field := userTokenFieldPrefix + serverName
	if c.inmemory != nil {
		c.innerMu.Lock()
		defer c.innerMu.Unlock()
		val, ok := c.inmemory.Load(sessionID)
		if !ok {
			return nil
		}
		m := val.(map[string]string)
		next := maps.Clone(m)
		delete(next, field)
		c.inmemory.Store(sessionID, next)
		return nil
	}
	return c.extClient.HDel(ctx, sessionID, field).Err()
}

// NewCache returns a new cache. Pass WithRedisClient to use an external redis
// store; otherwise an in-memory cache is returned.
func NewCache(opts ...func(*Cache)) (*Cache, error) {
	c := &Cache{}
	for _, opt := range opts {
		opt(c)
	}
	if c.extClient != nil {
		return c, nil
	}
	c.inmemory = &sync.Map{}
	c.expiries = map[string]*time.Timer{}
	return c, nil
}

// WithRedisClient configures the cache to use an existing redis client
func WithRedisClient(client *redis.Client) func(c *Cache) {
	return func(c *Cache) {
		if client != nil {
			c.extClient = client
		}
	}
}

// WithEncryptionKey sets the AES-256 key for encrypting user tokens in Redis.
func WithEncryptionKey(key []byte) func(c *Cache) {
	return func(c *Cache) {
		c.encryptionKey = key
	}
}
