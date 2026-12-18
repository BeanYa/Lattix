package sub

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"sync"
	"sync/atomic"

	"lattix/backend/internal/store"
)

const (
	publishedFileCacheCapacity = 256
	publishedFileCacheMaxBytes = int64(64 << 20)
	ruleArtifactsCacheCapacity = 256
	ruleArtifactsCacheMaxBytes = int64(48 << 20)
)

type publishedFileKey struct {
	userID int64
	format string
}

type publishedFileCacheEntry struct {
	key  publishedFileKey
	file store.SubscriptionFile
	etag string
	size int64
}

// publishedFileCache 是有界的进程内 LRU：热订阅请求直接命中内存，避免反复读取
// SQLite subscription_files.content BLOB 与重复计算 sha256。per-user generation
// 防止读穿请求在发布失效之后把旧快照/旧 ETag 写回缓存。
type publishedFileCache struct {
	mu          sync.Mutex
	entries     map[publishedFileKey]*list.Element
	order       *list.List
	capacity    int
	maxBytes    int64
	totalBytes  int64
	generations map[int64]uint64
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
	if c.maxBytes <= 0 {
		c.maxBytes = publishedFileCacheMaxBytes
	}
	if c.generations == nil {
		c.generations = make(map[int64]uint64)
	}
}

func (c *publishedFileCache) generationFor(userID int64) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	return c.generations[userID]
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

func (c *publishedFileCache) removeEntryLocked(element *list.Element) {
	entry := element.Value.(*publishedFileCacheEntry)
	c.order.Remove(element)
	delete(c.entries, entry.key)
	c.totalBytes -= entry.size
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

// upsertLocked 写入/替换单条 LRU 项，超出条目数或字节上限时淘汰最久未用项。
// 单条内容超过字节上限时拒绝缓存（调用方仍直接返回内存中的内容）。
func (c *publishedFileCache) upsertLocked(key publishedFileKey, file store.SubscriptionFile, etag string) bool {
	size := int64(len(file.Content))
	if element, ok := c.entries[key]; ok {
		c.removeEntryLocked(element)
	}
	if size > c.maxBytes {
		return false
	}
	entry := &publishedFileCacheEntry{key: key, file: file, etag: etag, size: size}
	element := c.order.PushFront(entry)
	c.entries[key] = element
	c.totalBytes += size
	for c.order.Len() > c.capacity || c.totalBytes > c.maxBytes {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.removeEntryLocked(oldest)
	}
	return true
}

func (c *publishedFileCache) put(key publishedFileKey, file store.SubscriptionFile, etag string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	c.upsertLocked(key, file, etag)
}

// putIfGeneration 仅在读穿开始后该用户未发生失效（generation 未变）时写回缓存。
// 返回 current=false 表示期间已失效，调用方应重读数据库而不能写回旧快照。
func (c *publishedFileCache) putIfGeneration(key publishedFileKey, file store.SubscriptionFile, etag string, gen uint64) (current bool, cached bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	if c.generations[key.userID] != gen {
		return false, false
	}
	return true, c.upsertLocked(key, file, etag)
}

func (c *publishedFileCache) invalidateUser(userID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	c.generations[userID]++
	for key, element := range c.entries {
		if key.userID == userID {
			c.removeEntryLocked(element)
		}
	}
}

func (s *Server) invalidatePublishedFiles(userID int64) {
	s.publishedFiles.invalidateUser(userID)
}

func (s *Server) loadPublishedSubscriptionFile(ctx context.Context, userID int64, format string) (store.SubscriptionFile, string, error) {
	key := publishedFileKey{userID: userID, format: format}
	for attempt := 0; attempt < 4; attempt++ {
		if file, etag, ok := s.publishedFiles.get(key); ok {
			return file, etag, nil
		}
		gen := s.publishedFiles.generationFor(userID)
		file, err := s.st.PublishedSubscriptionFile(ctx, userID, format)
		if err != nil {
			return store.SubscriptionFile{}, "", err
		}
		sum := sha256.Sum256(file.Content)
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		current, _ := s.publishedFiles.putIfGeneration(key, file, etag, gen)
		if current {
			return file, etag, nil
		}
		// 读取期间有新发布失效：重新检查缓存/重读数据库，绝不写回旧快照。
	}
	// 极端连续发布场景：直接返回数据库最新读取（不写入缓存，避免再次竞争）。
	file, err := s.st.PublishedSubscriptionFile(ctx, userID, format)
	if err != nil {
		return store.SubscriptionFile{}, "", err
	}
	sum := sha256.Sum256(file.Content)
	return file, `"` + hex.EncodeToString(sum[:]) + `"`, nil
}

func (s *Server) invalidateDeviceFiles(deviceID int64) {
	// 设备文件缓存使用负 userID 作为隔离命名空间：与用户缓存互不覆盖/失效。
	s.publishedDeviceFiles.invalidateUser(-deviceID)
}

// InvalidateDeviceFiles 供面板撤销设备时清除其文件缓存。
func (s *Server) InvalidateDeviceFiles(deviceID int64) {
	s.invalidateDeviceFiles(deviceID)
}

func (s *Server) loadDeviceSubscriptionFile(ctx context.Context, deviceID int64, format string) (store.SubscriptionFile, string, error) {
	key := publishedFileKey{userID: -deviceID, format: format}
	for attempt := 0; attempt < 4; attempt++ {
		if file, etag, ok := s.publishedDeviceFiles.get(key); ok {
			return file, etag, nil
		}
		gen := s.publishedDeviceFiles.generationFor(-deviceID)
		file, err := s.st.PublishedDeviceSubscriptionFile(ctx, deviceID, format)
		if err != nil {
			return store.SubscriptionFile{}, "", err
		}
		sum := sha256.Sum256(file.Content)
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		current, _ := s.publishedDeviceFiles.putIfGeneration(key, file, etag, gen)
		if current {
			return file, etag, nil
		}
	}
	file, err := s.st.PublishedDeviceSubscriptionFile(ctx, deviceID, format)
	if err != nil {
		return store.SubscriptionFile{}, "", err
	}
	sum := sha256.Sum256(file.Content)
	return file, `"` + hex.EncodeToString(sum[:]) + `"`, nil
}

type ruleArtifactsCacheEntry struct {
	key     string
	mihomo  []byte
	singbox []byte
	quanx   []byte
	size    int64
}

type ruleArtifactsCache struct {
	mu         sync.Mutex
	entries    map[string]*list.Element
	order      *list.List
	capacity   int
	maxBytes   int64
	totalBytes int64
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
	if c.maxBytes <= 0 {
		c.maxBytes = ruleArtifactsCacheMaxBytes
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

func (c *ruleArtifactsCache) removeEntryLocked(element *list.Element) {
	entry := element.Value.(*ruleArtifactsCacheEntry)
	c.order.Remove(element)
	delete(c.entries, entry.key)
	c.totalBytes -= entry.size
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

func (c *ruleArtifactsCache) put(entry *ruleArtifactsCacheEntry) {
	entry.size = int64(len(entry.mihomo) + len(entry.singbox) + len(entry.quanx))
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	if element, ok := c.entries[entry.key]; ok {
		c.removeEntryLocked(element)
	}
	if entry.size > c.maxBytes {
		return
	}
	element := c.order.PushFront(entry)
	c.entries[entry.key] = element
	c.totalBytes += entry.size
	for c.order.Len() > c.capacity || c.totalBytes > c.maxBytes {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.removeEntryLocked(oldest)
	}
}

// ruleArtifactCompileCount 统计实际解析/渲染规则集的次数（缓存命中不计），供
// 回归测试验证内存 + DB 两层缓存避免重复编译大规则集。
var ruleArtifactCompileCount atomic.Int64

// ruleArtifactPanicHook 仅测试用：非 nil 时在 leader 编译前调用以注入 panic 场景，
// 验证 singleflight leader panic 会转为 error 而不会让等待者收到 (nil, nil)。
var ruleArtifactPanicHook func(rule store.SubscriptionTemplateRule)

type ruleArtifactFlight struct {
	done  chan struct{}
	entry *ruleArtifactsCacheEntry
	err   error
}

// ruleArtifactFlights 对同一规则输入摘要的并发编译去重（singleflight），避免
// 批量发布多 worker 同时冷启动时重复编译同一大规则集。
type ruleArtifactFlights struct {
	mu    sync.Mutex
	calls map[string]*ruleArtifactFlight
}

func (g *ruleArtifactFlights) begin(key string) (*ruleArtifactFlight, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.calls == nil {
		g.calls = make(map[string]*ruleArtifactFlight)
	}
	if flight, ok := g.calls[key]; ok {
		return flight, false
	}
	flight := &ruleArtifactFlight{done: make(chan struct{})}
	g.calls[key] = flight
	return flight, true
}

func (g *ruleArtifactFlights) finish(key string, flight *ruleArtifactFlight, entry *ruleArtifactsCacheEntry, err error) {
	flight.entry = entry
	flight.err = err
	g.mu.Lock()
	if g.calls[key] == flight {
		delete(g.calls, key)
	}
	close(flight.done)
	g.mu.Unlock()
}

// ruleArtifactCacheKey 把渲染器版本纳入内存缓存与 singleflight 键：规则渲染语义
// 升级（subscriptionRenderVersion 递增）后不会复用旧版本产物。
func ruleArtifactCacheKey(sourceSHA string) string {
	return subscriptionRenderVersion + ":" + sourceSHA
}

func ruleArtifactsEntryFromDB(key string, cached map[string]store.SubscriptionRuleArtifact) *ruleArtifactsCacheEntry {
	mihomo, okMihomo := cached["mihomo"]
	singbox, okSingbox := cached["singbox"]
	quanx, okQuanx := cached["quanx"]
	if !okMihomo || !okSingbox || !okQuanx {
		return nil
	}
	return &ruleArtifactsCacheEntry{
		key: key, mihomo: mihomo.Content, singbox: singbox.Content, quanx: quanx.Content,
	}
}

func (s *Server) loadRuleArtifactsEntry(ctx context.Context, rule store.SubscriptionTemplateRule) (entry *ruleArtifactsCacheEntry, err error) {
	sourceSHA := rule.ContentSHA256
	key := ruleArtifactCacheKey(sourceSHA)
	if entry = s.ruleArtifactsCache.get(key); entry != nil {
		return entry, nil
	}
	flight, leader := s.ruleArtifactsFlights.begin(key)
	if !leader {
		<-flight.done
		return flight.entry, flight.err
	}
	defer func() {
		// leader panic 必须转为 error 并结束 flight，否则等待者会收到 (nil, nil)
		// 并在后续解引用时触发二次 panic。
		if recovered := recover(); recovered != nil {
			entry = nil
			err = fmt.Errorf("compile rule artifact %s panic: %v", rule.Name, recovered)
		}
		s.ruleArtifactsFlights.finish(key, flight, entry, err)
	}()
	if entry = s.ruleArtifactsCache.get(key); entry != nil {
		return entry, nil
	}
	if ruleArtifactPanicHook != nil {
		ruleArtifactPanicHook(rule)
	}
	if s.st != nil {
		cached, dbErr := s.st.SubscriptionRuleArtifacts(ctx, sourceSHA, subscriptionRenderVersion)
		if dbErr == nil {
			if entry = ruleArtifactsEntryFromDB(key, cached); entry != nil {
				s.ruleArtifactsCache.put(entry)
				return entry, nil
			}
		} else {
			log.Printf("subscription: load rule artifact cache %s: %v", key, dbErr)
		}
	}
	rules, err := parseRuleContent(string(rule.Content))
	if err != nil {
		return nil, fmt.Errorf("parse cached rule %s: %w", rule.Name, err)
	}
	ruleArtifactCompileCount.Add(1)
	mihomo, err := renderMihomoRuleSet(rules)
	if err != nil {
		return nil, err
	}
	singbox, err := renderSingboxRuleSet(rules)
	if err != nil {
		return nil, err
	}
	quanx := renderQuanXRuleSet(rules)
	entry = &ruleArtifactsCacheEntry{key: key, mihomo: mihomo, singbox: singbox, quanx: quanx}
	s.ruleArtifactsCache.put(entry)
	if s.st != nil {
		artifacts := []store.SubscriptionRuleArtifact{
			{SourceSHA256: sourceSHA, RenderVersion: subscriptionRenderVersion, Format: "mihomo", ContentType: "text/yaml; charset=utf-8", Content: mihomo},
			{SourceSHA256: sourceSHA, RenderVersion: subscriptionRenderVersion, Format: "singbox", ContentType: "application/json; charset=utf-8", Content: singbox},
			{SourceSHA256: sourceSHA, RenderVersion: subscriptionRenderVersion, Format: "quanx", ContentType: "text/plain; charset=utf-8", Content: quanx},
		}
		if saveErr := s.st.SaveSubscriptionRuleArtifacts(ctx, sourceSHA, subscriptionRenderVersion, artifacts); saveErr != nil {
			log.Printf("subscription: save rule artifact cache %s: %v", key, saveErr)
		}
	}
	return entry, nil
}

// buildRuleArtifactsCached 按规则内容 content_sha256 缓存三格式产物，避免每次发布
// 重复解析 YAML/规则语法并渲染（同一规则被多用户共享时只渲染一次）。
func (s *Server) buildRuleArtifactsCached(cached []store.SubscriptionTemplateRule) ([]store.SubscriptionRuleFile, error) {
	return s.buildRuleArtifactsCachedContext(context.Background(), cached)
}

func (s *Server) buildRuleArtifactsCachedContext(ctx context.Context, cached []store.SubscriptionTemplateRule) ([]store.SubscriptionRuleFile, error) {
	files := make([]store.SubscriptionRuleFile, 0, len(cached)*3)
	for _, cachedRule := range cached {
		entry, err := s.loadRuleArtifactsEntry(ctx, cachedRule)
		if err != nil {
			return nil, err
		}
		files = append(files,
			store.SubscriptionRuleFile{Name: cachedRule.Name, Format: "mihomo", SourceSHA256: cachedRule.ContentSHA256, ContentType: "text/yaml; charset=utf-8", Content: entry.mihomo},
			store.SubscriptionRuleFile{Name: cachedRule.Name, Format: "singbox", SourceSHA256: cachedRule.ContentSHA256, ContentType: "application/json; charset=utf-8", Content: entry.singbox},
			store.SubscriptionRuleFile{Name: cachedRule.Name, Format: "quanx", SourceSHA256: cachedRule.ContentSHA256, ContentType: "text/plain; charset=utf-8", Content: entry.quanx},
		)
	}
	return files, nil
}
