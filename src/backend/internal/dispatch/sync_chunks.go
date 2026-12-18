package dispatch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"lattix/backend/internal/ws"
	"lattix/shared"
)

// serverSupportsSyncChunks 报告服务器最近一次握手的 Agent 是否支持应用层分段同步。
func (d *Dispatcher) serverSupportsSyncChunks(ctx context.Context, serverID int64) bool {
	srv, err := d.st.ServerByID(ctx, serverID)
	if err != nil {
		return false
	}
	return srv.SupportsSyncChunks()
}

// sendChunkedEnvelope 把一条超过 16MiB 协议硬上限的逻辑命令按实际序列化载荷拆成
// 多条独立控制的 sync.chunk 信封（每条均远低于上限；默认原始分片 240KiB，base64
// 后序列化信封 < 512KiB，不触发传输层分片）。每条携带完整载荷 sha256、分片总数
// 与目标代际；Agent 暂存校验后按原 request_id/type 原子应用并回执。
func (d *Dispatcher) sendChunkedEnvelope(ctx context.Context, serverID int64, env shared.Envelope) error {
	if env.RequestID == "" {
		return fmt.Errorf("dispatch: chunked sync requires request_id")
	}
	total := len(env.Data)
	if total > shared.SyncChunkMaxBytes {
		return fmt.Errorf("dispatch: chunked sync payload %d bytes exceeds application limit %d bytes",
			total, shared.SyncChunkMaxBytes)
	}
	chunkCount := (total + shared.SyncChunkRawSize - 1) / shared.SyncChunkRawSize
	if chunkCount <= 0 || chunkCount > shared.SyncChunkMaxChunks {
		return fmt.Errorf("dispatch: chunked sync requires %d chunks (limit %d)", chunkCount, shared.SyncChunkMaxChunks)
	}
	target := shared.ExtractSyncTarget(env.Type, env.Data)
	digest := shared.DigestPayload(env.Data)
	for index := 0; index < chunkCount; index++ {
		start := index * shared.SyncChunkRawSize
		end := start + shared.SyncChunkRawSize
		if end > total {
			end = total
		}
		payload := shared.SyncChunkPayload{
			TransferID:        env.RequestID,
			OriginalType:      env.Type,
			OriginalRequestID: env.RequestID,
			OriginalTraceID:   env.TraceID,
			TargetKind:        target.Kind,
			TargetID:          target.ID,
			Generation:        target.Generation,
			ChunkIndex:        index,
			ChunkCount:        chunkCount,
			TotalBytes:        total,
			Digest:            digest,
			Data:              base64.StdEncoding.EncodeToString(env.Data[start:end]),
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("dispatch: marshal sync chunk %d/%d: %w", index+1, chunkCount, err)
		}
		chunkEnv := shared.Envelope{
			Kind:      shared.KindRequest,
			Type:      shared.TypeSyncChunk,
			RequestID: shared.NewMessageID(),
			TraceID:   env.TraceID,
			Data:      raw,
		}
		encoded, err := json.Marshal(chunkEnv)
		if err != nil {
			return fmt.Errorf("dispatch: encode sync chunk %d/%d: %w", index+1, chunkCount, err)
		}
		if len(encoded) > shared.MaxChunkedMessageBytes {
			return ws.FrameTooLargeError(len(encoded), shared.MaxChunkedMessageBytes)
		}
		if err := d.req.Send(ctx, serverID, chunkEnv); err != nil {
			return fmt.Errorf("dispatch: send sync chunk %d/%d: %w", index+1, chunkCount, err)
		}
	}
	return nil
}
