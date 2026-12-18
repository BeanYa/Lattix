package shared

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// 大帧分片协议（frame_chunk_v1）常量。
//
// 能力协商通过 WS 升级握手 HTTP 头进行（见 CapabilitiesHeader），而不是通过
// session.open/session.ready 的 JSON 载荷新增字段：旧版 Panel 对 session.open
// 使用 DisallowUnknownFields 严格解码，新增 JSON 字段会让新 Agent 无法连接旧 Panel；
// 未知 HTTP 头则会被所有旧版对端自然忽略，能力集为空，实现 100% 双向兼容。
const (
	// CapabilityFrameChunkV1 是分片重组协议能力标记。
	CapabilityFrameChunkV1 = "frame_chunk_v1"
	// CapabilityDeviceCredentialsV1 表示 Agent 支持带独立凭据/身份的客户端条目
	// （设备专属订阅凭据：ID 认证、email 统计身份分离）。旧 Agent 未声明时面板
	// 不下发设备凭据字段，旧订阅与旧 Agent 继续工作。
	CapabilityDeviceCredentialsV1 = "device_credentials_v1"
	// CapabilitiesHeader 是 WS 握手请求/响应中声明能力的 HTTP 头（逗号分隔）。
	CapabilitiesHeader = "X-Lattix-Capabilities"
	// TypeFrameChunk 是分片帧信封类型（传输层帧，不是业务 Envelope）。
	TypeFrameChunk = "frame.chunk"

	// FrameChunkThreshold 是启用分片发送的序列化后消息大小阈值（512 KiB）。
	FrameChunkThreshold = 512 << 10
	// FrameChunkSize 是单个分片承载的原始字节上限（256 KiB）；base64 后约
	// 350 KiB，远低于 1 MiB 的单帧读上限。
	FrameChunkSize = 256 << 10
	// MaxChunkedMessageBytes 是分片可承载的单条消息硬上限（16 MiB）。
	MaxChunkedMessageBytes = 16 << 20
	// MaxFrameChunks 是单条消息允许的最大分片数。
	MaxFrameChunks = 128
	// MaxConcurrentChunkMessages 是单连接同时进行中的重组消息上限。
	MaxConcurrentChunkMessages = 8
	// MaxBufferedChunkBytes 是单连接全部未完成重组消息声明的总字节上限（32 MiB），
	// 防止 8 条 16 MiB 消息并发重组造成 128 MiB 内存放大。
	MaxBufferedChunkBytes = 32 << 20
	// ChunkAssemblyTimeout 是单条未完成重组消息的存活上限（30s）。
	ChunkAssemblyTimeout = 30 * time.Second
	// ChunkGCInterval 是连接级重组器定时清理过期缓冲的默认周期。
	ChunkGCInterval = 5 * time.Second
)

// 分片协议错误。调用方可用 errors.Is 分类处理。
var (
	ErrChunkInvalid           = errors.New("shared: invalid frame chunk")
	ErrChunkTooLarge          = errors.New("shared: chunked frame exceeds maximum message size")
	ErrChunkTooMany           = errors.New("shared: frame chunk count exceeds limit")
	ErrChunkTooManyConcurrent = errors.New("shared: too many concurrent chunked messages")
	ErrChunkBufferLimit       = errors.New("shared: chunk assembler buffer limit exceeded")
	ErrChunkDuplicate         = errors.New("shared: duplicate frame chunk")
	ErrChunkOutOfOrder        = errors.New("shared: frame chunk out of order")
	ErrChunkMetadataMismatch  = errors.New("shared: frame chunk metadata mismatch")
	ErrChunkHashMismatch      = errors.New("shared: reassembled frame sha256 mismatch")
	ErrChunkSizeMismatch      = errors.New("shared: reassembled frame size mismatch")
)

// Capabilities 是不可变语义的能力集合（从握手头解析）。
type Capabilities map[string]bool

// ParseCapabilities 解析逗号分隔的能力声明，忽略空白与重复项。
func ParseCapabilities(value string) Capabilities {
	out := Capabilities{}
	for _, item := range strings.Split(value, ",") {
		name := strings.TrimSpace(item)
		if name == "" {
			continue
		}
		out[name] = true
	}
	return out
}

// NewCapabilities 构造包含指定能力名（空名忽略）的能力集合。
func NewCapabilities(names ...string) Capabilities {
	out := Capabilities{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name != "" {
			out[name] = true
		}
	}
	return out
}

// Has 报告能力集合是否包含指定能力。
func (c Capabilities) Has(name string) bool {
	if c == nil {
		return false
	}
	return c[name]
}

// SupportsFrameChunk 报告能力集合是否声明 frame_chunk_v1。
func (c Capabilities) SupportsFrameChunk() bool {
	return c.Has(CapabilityFrameChunkV1)
}

// SupportsDeviceCredentials 报告能力集合是否声明 device_credentials_v1。
func (c Capabilities) SupportsDeviceCredentials() bool {
	return c.Has(CapabilityDeviceCredentialsV1)
}

// SupportsSyncChunks 报告能力集合是否声明 sync_chunks_v1（应用层分段同步）。
func (c Capabilities) SupportsSyncChunks() bool {
	return c.Has(CapabilitySyncChunksV1)
}

// FormatCapabilities 将能力名序列化为握手头取值（去重、保序）。
func FormatCapabilities(names ...string) string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return strings.Join(out, ",")
}

// FrameChunk 是分片帧的线上信封（type="frame.chunk"）。
// Data 为原始消息字节的 base64 标准编码分片；收齐后按顺序拼接并校验
// total_bytes 与 sha256（hex 小写）。
type FrameChunk struct {
	Type       string `json:"type"`
	ChunkID    string `json:"chunk_id"`
	Index      int    `json:"index"`
	Total      int    `json:"total"`
	TotalBytes int    `json:"total_bytes"`
	SHA256     string `json:"sha256"`
	Data       string `json:"data"`
}

// validateFrameChunkFields 校验分片信封的结构字段（不解码 base64 载荷）。
func validateFrameChunkFields(c FrameChunk) error {
	if c.Type != TypeFrameChunk {
		return fmt.Errorf("%w: type must be %q", ErrChunkInvalid, TypeFrameChunk)
	}
	if !ValidMessageID(c.ChunkID) {
		return fmt.Errorf("%w: invalid chunk_id", ErrChunkInvalid)
	}
	if c.Total < 1 {
		return fmt.Errorf("%w: invalid total %d", ErrChunkInvalid, c.Total)
	}
	if c.Total > MaxFrameChunks {
		return fmt.Errorf("%w: total %d > %d", ErrChunkTooMany, c.Total, MaxFrameChunks)
	}
	if c.Index < 0 || c.Index >= c.Total {
		return fmt.Errorf("%w: index %d out of range [0,%d)", ErrChunkInvalid, c.Index, c.Total)
	}
	if c.TotalBytes < 1 || c.TotalBytes > MaxChunkedMessageBytes {
		return fmt.Errorf("%w: total_bytes %d out of range", ErrChunkTooLarge, c.TotalBytes)
	}
	rawSHA, err := hex.DecodeString(c.SHA256)
	if err != nil || len(rawSHA) != sha256.Size {
		return fmt.Errorf("%w: invalid sha256", ErrChunkInvalid)
	}
	return nil
}

// decodeFrameChunkData 解码并校验单个分片的 base64 原始字节载荷（唯一解码点）。
func decodeFrameChunkData(data string, maxChunkBytes int) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid base64 data: %v", ErrChunkInvalid, err)
	}
	if maxChunkBytes <= 0 || maxChunkBytes > FrameChunkSize {
		maxChunkBytes = FrameChunkSize
	}
	if len(raw) == 0 || len(raw) > maxChunkBytes {
		return nil, fmt.Errorf("%w: chunk data length %d out of range", ErrChunkInvalid, len(raw))
	}
	return raw, nil
}

// Validate 校验分片信封的结构、序号、体积与 base64 载荷（单次解码）。
func (c FrameChunk) Validate() error {
	if err := validateFrameChunkFields(c); err != nil {
		return err
	}
	_, err := decodeFrameChunkData(c.Data, FrameChunkSize)
	return err
}

// IsFrameChunk 报告原始 WS 文本帧是否为分片帧信封。
func IsFrameChunk(raw []byte) bool {
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	return probe.Type == TypeFrameChunk
}

// DecodeFrameChunk 解析并校验一条分片帧（单次 base64 解码）。
func DecodeFrameChunk(raw []byte) (FrameChunk, error) {
	chunk, _, err := DecodeFrameChunkWithData(raw)
	return chunk, err
}

// DecodeFrameChunkWithData 解析一条分片帧并同时返回已解码的原始字节。
// 网络收包路径使用本函数 + AcceptDecoded，避免 DecodeFrameChunk/Validate/Accept
// 对同一分片重复做三次 base64 解码。
func DecodeFrameChunkWithData(raw []byte) (FrameChunk, []byte, error) {
	var chunk FrameChunk
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&chunk); err != nil {
		return FrameChunk{}, nil, fmt.Errorf("%w: decode: %v", ErrChunkInvalid, err)
	}
	if err := validateFrameChunkFields(chunk); err != nil {
		return FrameChunk{}, nil, err
	}
	data, err := decodeFrameChunkData(chunk.Data, FrameChunkSize)
	if err != nil {
		return FrameChunk{}, nil, err
	}
	return chunk, data, nil
}

// EncodeFrameChunks 将原始消息字节切分为分片帧列表（<= FrameChunkSize 原始字节/片）。
// 超过 MaxChunkedMessageBytes 或分片数超过 MaxFrameChunks 时拒绝。
func EncodeFrameChunks(payload []byte) ([]FrameChunk, error) {
	if len(payload) == 0 {
		return nil, fmt.Errorf("%w: empty payload", ErrChunkInvalid)
	}
	if len(payload) > MaxChunkedMessageBytes {
		return nil, fmt.Errorf("%w: %d bytes > %d bytes", ErrChunkTooLarge, len(payload), MaxChunkedMessageBytes)
	}
	total := (len(payload) + FrameChunkSize - 1) / FrameChunkSize
	if total > MaxFrameChunks {
		return nil, fmt.Errorf("%w: %d chunks > %d chunks", ErrChunkTooMany, total, MaxFrameChunks)
	}
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	chunkID := NewMessageID()
	chunks := make([]FrameChunk, 0, total)
	for index := 0; index < total; index++ {
		start := index * FrameChunkSize
		end := start + FrameChunkSize
		if end > len(payload) {
			end = len(payload)
		}
		chunks = append(chunks, FrameChunk{
			Type:       TypeFrameChunk,
			ChunkID:    chunkID,
			Index:      index,
			Total:      total,
			TotalBytes: len(payload),
			SHA256:     digest,
			Data:       base64.StdEncoding.EncodeToString(payload[start:end]),
		})
	}
	return chunks, nil
}

// ChunkAssemblerOptions 配置 ChunkAssembler；零值字段回退到协议默认值。
type ChunkAssemblerOptions struct {
	MaxMessageBytes  int
	MaxChunks        int
	MaxConcurrent    int
	MaxChunkBytes    int
	MaxBufferedBytes int
	Timeout          time.Duration
	Now              func() time.Time
}

// DefaultChunkAssemblerOptions 返回协议默认的重组器限额。
func DefaultChunkAssemblerOptions() ChunkAssemblerOptions {
	return ChunkAssemblerOptions{
		MaxMessageBytes:  MaxChunkedMessageBytes,
		MaxChunks:        MaxFrameChunks,
		MaxConcurrent:    MaxConcurrentChunkMessages,
		MaxChunkBytes:    FrameChunkSize,
		MaxBufferedBytes: MaxBufferedChunkBytes,
		Timeout:          ChunkAssemblyTimeout,
	}
}

func (o ChunkAssemblerOptions) withDefaults() ChunkAssemblerOptions {
	if o.MaxMessageBytes <= 0 || o.MaxMessageBytes > MaxChunkedMessageBytes {
		o.MaxMessageBytes = MaxChunkedMessageBytes
	}
	if o.MaxChunks <= 0 || o.MaxChunks > MaxFrameChunks {
		o.MaxChunks = MaxFrameChunks
	}
	if o.MaxConcurrent <= 0 || o.MaxConcurrent > MaxConcurrentChunkMessages {
		o.MaxConcurrent = MaxConcurrentChunkMessages
	}
	if o.MaxChunkBytes <= 0 || o.MaxChunkBytes > FrameChunkSize {
		o.MaxChunkBytes = FrameChunkSize
	}
	if o.MaxBufferedBytes <= 0 || o.MaxBufferedBytes > MaxBufferedChunkBytes {
		o.MaxBufferedBytes = MaxBufferedChunkBytes
	}
	if o.Timeout <= 0 {
		o.Timeout = ChunkAssemblyTimeout
	}
	return o
}

// ChunkAssembler 是单连接使用的大帧分片重组器：线程安全、有界内存、带超时 GC。
// 每个连接独立持有一个实例，断连时调用 Reset 立即释放全部未完成缓冲。
type ChunkAssembler struct {
	mu       sync.Mutex
	opts     ChunkAssemblerOptions
	pending  map[string]*chunkAssembly
	bytes    int // 所有未完成重组已缓存的原始字节总量
	reserved int // 所有未完成重组已声明的 total_bytes 预留总量
}

type chunkAssembly struct {
	chunkID    string
	total      int
	totalBytes int
	sha256     string
	nextIndex  int
	data       []byte
	createdAt  time.Time
}

// NewChunkAssembler 创建重组器。
func NewChunkAssembler(opts ChunkAssemblerOptions) *ChunkAssembler {
	return &ChunkAssembler{
		opts:    opts.withDefaults(),
		pending: make(map[string]*chunkAssembly),
	}
}

func (a *ChunkAssembler) now() time.Time {
	if a.opts.Now != nil {
		return a.opts.Now()
	}
	return time.Now()
}

// Accept 接收一条分片；收齐时返回重组后的原始字节与 complete=true。
// 任何协议违规都会丢弃对应的未完成重组缓冲（防止损坏缓冲长期占用内存）。
// base64 载荷只在本方法内解码一次。
func (a *ChunkAssembler) Accept(chunk FrameChunk) (assembled []byte, complete bool, err error) {
	if a == nil {
		return nil, false, fmt.Errorf("%w: assembler is nil", ErrChunkInvalid)
	}
	if err := validateFrameChunkFields(chunk); err != nil {
		return nil, false, err
	}
	raw, err := decodeFrameChunkData(chunk.Data, a.opts.MaxChunkBytes)
	if err != nil {
		return nil, false, err
	}
	return a.AcceptDecoded(chunk, raw)
}

// AcceptDecoded 接收一条已解码的分片载荷（网络路径配合 DecodeFrameChunkWithData
// 使用，整条收包链路仅做一次 base64 解码）。
func (a *ChunkAssembler) AcceptDecoded(chunk FrameChunk, raw []byte) (assembled []byte, complete bool, err error) {
	if a == nil {
		return nil, false, fmt.Errorf("%w: assembler is nil", ErrChunkInvalid)
	}
	if err := validateFrameChunkFields(chunk); err != nil {
		return nil, false, err
	}
	if len(raw) == 0 || len(raw) > a.opts.MaxChunkBytes {
		return nil, false, fmt.Errorf("%w: chunk data length %d out of range", ErrChunkInvalid, len(raw))
	}
	if chunk.Total > a.opts.MaxChunks {
		return nil, false, fmt.Errorf("%w: %d chunks > %d chunks", ErrChunkTooMany, chunk.Total, a.opts.MaxChunks)
	}
	if chunk.TotalBytes > a.opts.MaxMessageBytes {
		return nil, false, fmt.Errorf("%w: %d bytes > %d bytes", ErrChunkTooLarge, chunk.TotalBytes, a.opts.MaxMessageBytes)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.gcExpiredLocked(now)

	assembly, exists := a.pending[chunk.ChunkID]
	if !exists {
		if len(a.pending) >= a.opts.MaxConcurrent {
			return nil, false, fmt.Errorf("%w: limit %d", ErrChunkTooManyConcurrent, a.opts.MaxConcurrent)
		}
		if chunk.Index != 0 {
			return nil, false, fmt.Errorf("%w: first chunk index %d, want 0", ErrChunkOutOfOrder, chunk.Index)
		}
		if a.reserved+chunk.TotalBytes > a.opts.MaxBufferedBytes {
			return nil, false, fmt.Errorf("%w: reserved %d bytes + %d bytes > %d bytes",
				ErrChunkBufferLimit, a.reserved, chunk.TotalBytes, a.opts.MaxBufferedBytes)
		}
		assembly = &chunkAssembly{
			chunkID:    chunk.ChunkID,
			total:      chunk.Total,
			totalBytes: chunk.TotalBytes,
			sha256:     strings.ToLower(chunk.SHA256),
			// 仅预留首片容量，避免首片即按 16MiB 预分配造成内存放大。
			data:      make([]byte, 0, min(chunk.TotalBytes, len(raw))),
			createdAt: now,
		}
		a.pending[chunk.ChunkID] = assembly
		a.reserved += assembly.totalBytes
	} else {
		if assembly.total != chunk.Total || assembly.totalBytes != chunk.TotalBytes ||
			assembly.sha256 != strings.ToLower(chunk.SHA256) {
			a.dropLocked(chunk.ChunkID, assembly)
			return nil, false, fmt.Errorf("%w: chunk metadata differs from first chunk", ErrChunkMetadataMismatch)
		}
		if chunk.Index < assembly.nextIndex {
			a.dropLocked(chunk.ChunkID, assembly)
			return nil, false, fmt.Errorf("%w: index %d already received", ErrChunkDuplicate, chunk.Index)
		}
		if chunk.Index > assembly.nextIndex {
			a.dropLocked(chunk.ChunkID, assembly)
			return nil, false, fmt.Errorf("%w: index %d, want %d", ErrChunkOutOfOrder, chunk.Index, assembly.nextIndex)
		}
	}

	if assembly.nextIndex+1 > assembly.total {
		a.dropLocked(chunk.ChunkID, assembly)
		return nil, false, fmt.Errorf("%w: too many chunks received", ErrChunkSizeMismatch)
	}
	if len(assembly.data)+len(raw) > assembly.totalBytes {
		a.dropLocked(chunk.ChunkID, assembly)
		return nil, false, fmt.Errorf("%w: reassembled bytes exceed total_bytes %d", ErrChunkSizeMismatch, assembly.totalBytes)
	}
	assembly.data = append(assembly.data, raw...)
	assembly.nextIndex++
	a.bytes += len(raw)

	if assembly.nextIndex < assembly.total {
		return nil, false, nil
	}
	a.dropLocked(chunk.ChunkID, assembly)
	if len(assembly.data) != assembly.totalBytes {
		return nil, false, fmt.Errorf("%w: got %d bytes, want %d bytes", ErrChunkSizeMismatch, len(assembly.data), assembly.totalBytes)
	}
	sum := sha256.Sum256(assembly.data)
	if hex.EncodeToString(sum[:]) != assembly.sha256 {
		return nil, false, fmt.Errorf("%w", ErrChunkHashMismatch)
	}
	out := make([]byte, len(assembly.data))
	copy(out, assembly.data)
	return out, true, nil
}

func (a *ChunkAssembler) dropLocked(id string, assembly *chunkAssembly) {
	if assembly == nil {
		return
	}
	delete(a.pending, id)
	a.bytes -= len(assembly.data)
	a.reserved -= assembly.totalBytes
	if a.bytes < 0 {
		a.bytes = 0
	}
	if a.reserved < 0 {
		a.reserved = 0
	}
}

// GCExpired 清理超过 Timeout 未完成的缓冲，返回清理条数。
func (a *ChunkAssembler) GCExpired() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gcExpiredLocked(a.now())
}

func (a *ChunkAssembler) gcExpiredLocked(now time.Time) int {
	if len(a.pending) == 0 {
		return 0
	}
	removed := 0
	for id, assembly := range a.pending {
		if now.Sub(assembly.createdAt) < a.opts.Timeout {
			continue
		}
		a.dropLocked(id, assembly)
		removed++
	}
	if a.bytes < 0 {
		a.bytes = 0
	}
	return removed
}

// Reset 立即丢弃全部未完成重组缓冲（连接断开时调用）。
func (a *ChunkAssembler) Reset() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.pending = make(map[string]*chunkAssembly)
	a.bytes = 0
	a.reserved = 0
	a.mu.Unlock()
}

// Pending 返回当前进行中的重组消息数与已缓冲的原始字节数（监控/测试用）。
func (a *ChunkAssembler) Pending() (messages int, bufferedBytes int) {
	if a == nil {
		return 0, 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pending), a.bytes
}
