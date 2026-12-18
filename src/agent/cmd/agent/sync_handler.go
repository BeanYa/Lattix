package main

import (
	"encoding/json"
	"log"
	"strconv"
	"strings"

	"lattix/shared"
)

// guardSyncTarget 在应用一条权威命令前检查目标代际/摘要：
//   - 旧代际/同代不同摘要：显式 Conflict 回执，不应用（防止旧版本覆盖新撤销）；
//   - 同代同摘要：幂等重放缓存回执，不重复应用；
//   - 新代际/无历史：允许继续应用。
func guardSyncTarget(sc *safeConn, env shared.Envelope, ctx *agentContext, target shared.SyncTarget, digest string) bool {
	if target.Kind == "" || target.ID <= 0 {
		return true
	}
	decision, cached := ctx.syncState().BeginDirect(target, digest)
	switch decision {
	case syncApply:
		return true
	case syncDuplicate:
		if cached != nil {
			replyCachedResponse(sc, env, *cached)
		} else {
			replyCode(sc, env, shared.CodeOK, "", struct{}{})
		}
		return false
	case syncStale:
		replyCode(sc, env, shared.CodeConflict, "stale sync generation ignored", struct{}{})
		return false
	case syncConflict:
		replyCode(sc, env, shared.CodeConflict, "sync generation conflict", struct{}{})
		return false
	default:
		replyCode(sc, env, shared.CodeConflict, "sync target rejected", struct{}{})
		return false
	}
}

func replyCachedResponse(sc *safeConn, env shared.Envelope, cached syncCachedResponse) {
	data := cached.Data
	if len(data) == 0 {
		data = json.RawMessage(`{}`)
	}
	_ = sc.writeJSON(shared.Envelope{
		Kind: shared.KindResponse, Type: env.Type, RequestID: env.RequestID, TraceID: env.TraceID,
		Code: cached.Code, Message: cached.Message, Data: data,
	})
}

func replyTransferResponse(sc *safeConn, res syncStageResult, cached syncCachedResponse) {
	data := cached.Data
	if len(data) == 0 {
		data = json.RawMessage(`{}`)
	}
	_ = sc.writeJSON(shared.Envelope{
		Kind: shared.KindResponse, Type: res.OriginalType, RequestID: res.OriginalRequestID,
		TraceID: res.OriginalTraceID, Code: cached.Code, Message: cached.Message, Data: data,
	})
}

// handleSyncChunk 暂存一个应用层分片；成功暂存不回执（保持单逻辑命令只有一条
// 原 request_id 回执），收齐并校验摘要后把完整载荷按原 type/request_id 交给
// 正常命令处理器原子应用并回传捕获的回执。失败显式按原命令回执错误，绝不静默。
func handleSyncChunk(sc *safeConn, env shared.Envelope, latency *latencyTracker, ctx *agentContext) {
	var p shared.SyncChunkPayload
	if err := json.Unmarshal(env.Data, &p); err != nil {
		replyCode(sc, env, shared.CodeInvalidArgument, "invalid sync chunk payload", struct{}{})
		return
	}
	coord := ctx.syncState()
	res := coord.Stage(p)
	switch res.Outcome {
	case syncStageStaged:
		return
	case syncStageDuplicate:
		if res.Cached != nil {
			replyTransferResponse(sc, res, *res.Cached)
		}
		return
	case syncStageStale, syncStageConflict, syncStageLimit:
		code := shared.CodeConflict
		if res.Outcome == syncStageLimit {
			code = shared.CodeInternalError
		}
		msg := res.Message
		if msg == "" {
			msg = "sync chunk rejected"
		}
		resp := syncCachedResponse{Code: code, Message: msg, Data: json.RawMessage(`{}`)}
		coord.CacheFailure(p.TransferID, resp)
		replyTransferResponse(sc, res, resp)
		return
	case syncStageComplete:
		innerEnv := shared.Envelope{
			Kind: shared.KindRequest, Type: res.OriginalType,
			RequestID: res.OriginalRequestID, TraceID: res.OriginalTraceID, Data: res.Data,
		}
		var captured *shared.Envelope
		direct := *ctx
		direct.queue = nil
		if ctx.syncApply != nil {
			captured = ctx.syncApply(innerEnv, &direct, latency)
		} else {
			capConn := &safeConn{capture: func(resp shared.Envelope) {
				copy := resp
				captured = &copy
			}}
			handle(capConn, innerEnv, latency, &direct)
		}
		if captured == nil {
			captured = &shared.Envelope{
				Kind: shared.KindResponse, Type: res.OriginalType, RequestID: res.OriginalRequestID,
				TraceID: res.OriginalTraceID, Code: shared.CodeInternalError,
				Message: "sync inner command produced no response", Data: json.RawMessage(`{}`),
			}
		}
		success := captured.Code == shared.CodeOK || captured.Code == shared.CodeAccepted
		resp := syncCachedResponse{Code: captured.Code, Message: captured.Message, Data: captured.Data}
		coord.registerCompletedTransfer(p.TransferID, res.Target, p.Digest, resp, success)
		if !success {
			coord.discardTransfer(p.TransferID)
		}
		log.Printf("sync.chunk applied transfer=%s type=%s chunks=%d bytes=%d success=%t code=%s",
			p.TransferID, res.OriginalType, p.ChunkCount, p.TotalBytes, success, captured.Code)
		if err := sc.writeJSON(*captured); err != nil {
			log.Printf("reply sync inner type=%s request_id=%s: %v", res.OriginalType, res.OriginalRequestID, err)
		}
		return
	case syncStageIgnored:
		return
	default:
		replyTransferResponse(sc, res, syncCachedResponse{
			Code: shared.CodeInternalError, Message: "unexpected sync stage state", Data: json.RawMessage(`{}`),
		})
	}
}

// nodesHaveAppliedSync 报告命令涉及的任一节点是否已应用权威 SyncClients 代际。
// 一旦有权威快照，任何无代际/非 SyncClients 的增量用户或设备变更都可能是旧排队
// 重试，必须拒绝以免重新加回已撤销/停用/解除分配身份。
func nodesHaveAppliedSync(ctx *agentContext, nodes map[string]shared.UserNodeParams) bool {
	for tag := range nodes {
		if !strings.HasPrefix(tag, "node_") {
			continue
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(tag, "node_"), 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		if ctx.syncState().HasAppliedTarget(shared.SyncTarget{Kind: "node", ID: id}) {
			return true
		}
	}
	return false
}
