package capability

import (
	"sync"
	"time"
)

const (
	// DefaultResourceCacheTTL 是资料内容在内存里的默认保鲜时间（30 秒），
	// 参考 openai/mcpfs：避免短时间内反复联网读同一份资料，又不至于长期陈旧。
	DefaultResourceCacheTTL = 30 * time.Second
	// 每个外部服务独立的缓存上限：最多 256 份资料、总大小不超过 16 MiB，
	// 防止单个话多或超大的服务把宿主机内存吃爆。
	maxCacheEntriesPerAdapter = 256
	maxCacheBytesPerAdapter   = 16 << 20
)

type cacheEntry struct {
	data      []byte
	expiresAt time.Time
}

type adapterBucket struct {
	entries map[string]cacheEntry
	order   []string // 按写入先后排队的路径，容量满时先淘汰最老的
	bytes   int
}

// resourceCache 按外部服务（adapter）分桶保存资料的短期内存缓存。
// 这样某个工具跑完后，可以精准只清掉“它所属那一个服务”的资料缓存，不误伤别的服务。
type resourceCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	buckets map[string]*adapterBucket
}

func newResourceCache(ttl time.Duration) *resourceCache {
	return &resourceCache{
		ttl:     ttl,
		now:     time.Now,
		buckets: map[string]*adapterBucket{},
	}
}

func (c *resourceCache) setTTL(ttl time.Duration) {
	c.mu.Lock()
	c.ttl = ttl
	if ttl <= 0 {
		c.buckets = map[string]*adapterBucket{}
	}
	c.mu.Unlock()
}

func (c *resourceCache) get(adapter, path string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ttl <= 0 {
		return nil, false
	}
	b := c.buckets[adapter]
	if b == nil {
		return nil, false
	}
	ent, ok := b.entries[path]
	if !ok {
		return nil, false
	}
	if !c.now().Before(ent.expiresAt) {
		c.deleteLocked(b, path)
		return nil, false
	}
	// 返回副本，避免调用方修改切片内容污染缓存。
	return append([]byte(nil), ent.data...), true
}

func (c *resourceCache) put(adapter, path string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ttl <= 0 || len(data) > maxCacheBytesPerAdapter {
		return
	}
	b := c.buckets[adapter]
	if b == nil {
		b = &adapterBucket{entries: map[string]cacheEntry{}}
		c.buckets[adapter] = b
	}
	if _, exists := b.entries[path]; exists {
		c.deleteLocked(b, path)
	}
	for len(b.entries) >= maxCacheEntriesPerAdapter || b.bytes+len(data) > maxCacheBytesPerAdapter {
		if len(b.order) == 0 {
			break
		}
		oldest := b.order[0]
		c.deleteLocked(b, oldest)
	}
	copied := append([]byte(nil), data...)
	b.entries[path] = cacheEntry{
		data:      copied,
		expiresAt: c.now().Add(c.ttl),
	}
	b.order = append(b.order, path)
	b.bytes += len(copied)
}

func (c *resourceCache) deleteLocked(b *adapterBucket, path string) {
	ent, ok := b.entries[path]
	if !ok {
		return
	}
	delete(b.entries, path)
	b.bytes -= len(ent.data)
	for i, p := range b.order {
		if p == path {
			b.order = append(b.order[:i], b.order[i+1:]...)
			break
		}
	}
}

// invalidateAdapter 清空指定外部服务名下的全部资料缓存。
func (c *resourceCache) invalidateAdapter(adapter string) {
	c.mu.Lock()
	delete(c.buckets, adapter)
	c.mu.Unlock()
}
