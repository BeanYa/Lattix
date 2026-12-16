package sub

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"

	"lattix/backend/internal/store"
)

const publishedFileCacheCapacity = 256

type publishedFileKey struct {
	userID int64
	format string
}

type publishedFileCacheEntry struct {
	key  publishedFileKey
	file store.SubscriptionFile
	etag string
}

// publishedFileCache 是有界的进程内 LRU：热订阅请求直接命中内存，避免反复读取
// SQLite subscription_files.content BLOB 与重复计算 sha256。
type publishedFileCache struct {
	mu       sync.Mutex
	entries  map[publishedFileKey]*list.Element
	order    *list.List
	capacity int
}

func (c *publishedFileCache) ensureLocked() {
	if c.entries == nil {
		c.entries = make(map[publishedFileKey]*list.Element)
	}
	if c.order == nil {
		c.order = list.New()
	}
	if c.capacity <= 0 {
		c.capacity = publishedFileCacheCapacity
	}
}

func (c *publishedFileCache) get(key publishedFileKey) (store.SubscriptionFile, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return store.SubscriptionFile{}, "", false
	}
	element, ok := c.entries[key]
	if !ok {
		return store.SubscriptionFile{}, "", false
	}
	c.order.MoveToFront(element)
	entry := element.Value.(*publishedFileCacheEntry)
	return entry.file, entry.etag, true
}

func (c *publishedFileCache) put(key publishedFileKey, file store.SubscriptionFile, etag string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	if element, ok := c.entries[key]; ok {
		entry := element.Value.(*publishedFileCacheEntry)
		entry.file = file
		entry.etag = etag
		c.order.MoveToFront(element)
		return
	}
	entry := &publishedFileCacheEntry{key: key, file: file, etag: etag}
	element := c.order.PushFront(entry)
	c.entries[key] = element
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		old := oldest.Value.(*publishedFileCacheEntry)
		delete(c.entries, old.key)
	}
}

func (c *publishedFileCache) invalidateUser(userID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return
	}
	for key, element := range c.entries {
		if key.userID != userID {
			continue
		}
		c.order.Remove(element)
		delete(c.entries, key)
	}
}

func (s *Server) invalidatePublishedFiles(userID int64) {
	s.publishedFiles.invalidateUser(userID)
}

func (s *Server) loadPublishedSubscriptionFile(ctx context.Context, userID int64, format string) (store.SubscriptionFile, string, error) {
	key := publishedFileKey{userID: userID, format: format}
	if file, etag, ok := s.publishedFiles.get(key); ok {
		return file, etag, nil
	}
	file, err := s.st.PublishedSubscriptionFile(ctx, userID, format)
	if err != nil {
		return store.SubscriptionFile{}, "", err
	}
	sum := sha256.Sum256(file.Content)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	s.publishedFiles.put(key, file, etag)
	return file, etag, nil
}

const ruleArtifactsCacheCapacity = 256

type ruleArtifactsCacheEntry struct {
	key     string
	mihomo  []byte
	singbox []byte
	quanx   []byte
}

type ruleArtifactsCache struct {
	mu       sync.Mutex
	entries  map[string]*list.Element
	order    *list.List
	capacity int
}

func (c *ruleArtifactsCache) ensureLocked() {
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
	}
	if c.order == nil {
		c.order = list.New()
	}
	if c.capacity <= 0 {
		c.capacity = ruleArtifactsCacheCapacity
	}
}

func (c *ruleArtifactsCache) get(key string) *ruleArtifactsCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return nil
	}
	element, ok := c.entries[key]
	if !ok {
		return nil
	}
	c.order.MoveToFront(element)
	return element.Value.(*ruleArtifactsCacheEntry)
}

func (c *ruleArtifactsCache) put(entry *ruleArtifactsCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	if element, ok := c.entries[entry.key]; ok {
		element.Value = entry
		c.order.MoveToFront(element)
		return
	}
	element := c.order.PushFront(entry)
	c.entries[entry.key] = element
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		old := oldest.Value.(*ruleArtifactsCacheEntry)
		delete(c.entries, old.key)
	}
}

// buildRuleArtifactsCached 按规则内容 content_sha256 缓存三格式产物，避免每次发布
// 重复解析 YAML/规则语法并渲染（同一规则被多用户共享时只渲染一次）。
func (s *Server) buildRuleArtifactsCached(cached []store.SubscriptionTemplateRule) ([]store.SubscriptionRuleFile, error) {
	files := make([]store.SubscriptionRuleFile, 0, len(cached)*3)
	for _, cachedRule := range cached {
		entry := s.ruleArtifactsCache.get(cachedRule.ContentSHA256)
		if entry == nil {
			rules, err := parseRuleContent(string(cachedRule.Content))
			if err != nil {
				return nil, fmt.Errorf("parse cached rule %s: %w", cachedRule.Name, err)
			}
			mihomo, err := renderMihomoRuleSet(rules)
			if err != nil {
				return nil, err
			}
			singbox, err := renderSingboxRuleSet(rules)
			if err != nil {
				return nil, err
			}
			quanx := renderQuanXRuleSet(rules)
			entry = &ruleArtifactsCacheEntry{
				key: cachedRule.ContentSHA256, mihomo: mihomo, singbox: singbox, quanx: quanx,
			}
			s.ruleArtifactsCache.put(entry)
		}
		files = append(files,
			store.SubscriptionRuleFile{Name: cachedRule.Name, Format: "mihomo", SourceSHA256: cachedRule.ContentSHA256, ContentType: "text/yaml; charset=utf-8", Content: entry.mihomo},
			store.SubscriptionRuleFile{Name: cachedRule.Name, Format: "singbox", SourceSHA256: cachedRule.ContentSHA256, ContentType: "application/json; charset=utf-8", Content: entry.singbox},
			store.SubscriptionRuleFile{Name: cachedRule.Name, Format: "quanx", SourceSHA256: cachedRule.ContentSHA256, ContentType: "text/plain; charset=utf-8", Content: entry.quanx},
		)
	}
	return files, nil
}
