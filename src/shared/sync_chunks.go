package shared

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
)

const (
	// CapabilitySyncChunksV1 表示 Agent 支持应用层同步分段协议（sync.chunk）：
	// 当单条逻辑命令的序列化信封超过 16MiB 协议硬上限时，Panel 按实际 envelope
	// 字节量拆成多个独立控制的 chunk 消息，Agent 有界暂存、校验摘要后原子应用，
	// 并以原命令 request_id/type 回执（不改变命令队列/状态机语义）。
	CapabilitySyncChunksV1 = "sync_chunks_v1"
	// TypeSyncChunk 是应用层分段同步消息类型（传输层独立控制的 Envelope）。
	TypeSyncChunk = "sync.chunk"

	// SyncChunkRawSize 是单段原始载荷大小（base64 后约 320KiB，序列化信封
	// 低于 frame_chunk_v1 512KiB 阈值与旧版 1MiB 单帧读限）。
	SyncChunkRawSize = 240 << 10
	// SyncChunkMaxBytes / SyncChunkMaxChunks 是 Panel/Agent 分段暂存的资源边界：
	// 超过时显式失败（不截断、不把部分集合当全量），避免无界内存/磁盘占用。
	SyncChunkMaxBytes     = 512 << 20
	SyncChunkMaxChunks    = 4096
	SyncChunkMaxTransfers = 16
)

// SyncChunkPayload 是一条应用层分段消息：Data 为完整内层载荷 JSON 字节的
// 分片（base64），按 ChunkIndex 暂存；收齐全部 ChunkCount 且总字节/摘要匹配后，
// Agent 才把完整载荷按 OriginalType/OriginalRequestID 交给正常命令处理并回执。
type SyncChunkPayload struct {
	TransferID        string `json:"transfer_id"` // 原逻辑命令 request_id（重试幂等键）
	OriginalType      string `json:"original_type"`
	OriginalRequestID string `json:"original_request_id"`
	OriginalTraceID   string `json:"original_trace_id"`
	TargetKind        string `json:"target_kind,omitempty"`
	TargetID          int64  `json:"target_id,omitempty"`
	Generation        int64  `json:"generation,omitempty"`
	ChunkIndex        int    `json:"chunk_index"`
	ChunkCount        int    `json:"chunk_count"`
	TotalBytes        int    `json:"total_bytes"`
	Digest            string `json:"digest"`
	Data              string `json:"data"`
}

// SyncTarget 标识权威同步/全量期望状态的目标与单调代际（generation>0 时用于
// 防止旧版本同步覆盖新撤销：Agent 拒绝低于已应用代际或同代不同摘要的载荷）。
type SyncTarget struct {
	Kind       string
	ID         int64
	Generation int64
}

// Key 返回 Agent 侧代际保护键；Generation<=0 或目标缺失时返回空串。
func (t SyncTarget) Key() string {
	if t.Generation <= 0 || t.Kind == "" || t.ID <= 0 {
		return ""
	}
	return t.Kind + ":" + strconv.FormatInt(t.ID, 10)
}

// ExtractSyncTarget 从逻辑命令类型与原始 Data 提取目标/代际（不解析大数组）。
func ExtractSyncTarget(typ string, data json.RawMessage) SyncTarget {
	switch typ {
	case TypeAddUser:
		var p struct {
			SyncClients    bool           `json:"sync_clients"`
			SyncGeneration int64          `json:"sync_generation"`
			Nodes          map[string]any `json:"nodes"`
		}
		if json.Unmarshal(data, &p) != nil {
			return SyncTarget{}
		}
		t := SyncTarget{Kind: "node", Generation: p.SyncGeneration}
		if len(p.Nodes) == 1 {
			for tag := range p.Nodes {
				if id, ok := parseNodeTagID(tag); ok {
					t.ID = id
				}
			}
		}
		if !p.SyncClients && t.Generation <= 0 {
			return SyncTarget{}
		}
		return t
	case TypeApplySharedEndpoint:
		var p struct {
			EndpointID     int64 `json:"endpoint_id"`
			SyncGeneration int64 `json:"sync_generation"`
		}
		if json.Unmarshal(data, &p) != nil {
			return SyncTarget{}
		}
		return SyncTarget{Kind: "endpoint", ID: p.EndpointID, Generation: p.SyncGeneration}
	case TypeApplyNode:
		var p struct {
			NodeID         int64 `json:"node_id"`
			SyncGeneration int64 `json:"sync_generation"`
		}
		if json.Unmarshal(data, &p) != nil {
			return SyncTarget{}
		}
		return SyncTarget{Kind: "node", ID: p.NodeID, Generation: p.SyncGeneration}
	default:
		return SyncTarget{}
	}
}

func parseNodeTagID(tag string) (int64, bool) {
	if !strings.HasPrefix(tag, "node_") {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(tag, "node_"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// DigestPayload 返回原始载荷 JSON 字节的 sha256 hex 摘要。
func DigestPayload(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
