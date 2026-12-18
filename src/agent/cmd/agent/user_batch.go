package main

import (
	"encoding/json"
	"log"
	"runtime/debug"

	"lattix/agent/internal/xray"
	"lattix/shared"
)

// applyUserBatchFn is injectable in tests to exercise apply-stage panic recovery.
var applyUserBatchFn = func(mgr *xray.Manager, mutations []xray.UserMutation) []error {
	return mgr.ApplyUserMutations(mutations)
}

type queuedUserBatchItem struct {
	env      shared.Envelope
	mutation xray.UserMutation
}

func replyUserBatchSafely(writer *safeConn, env shared.Envelope, reply func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic recovered replying user batch request_id=%s type=%s: %v\n%s",
				env.RequestID, env.Type, r, debug.Stack())
		}
	}()
	reply()
}

func (c *agentContext) replyUserBatchInternalError(writer *safeConn, env shared.Envelope, cause any) {
	log.Printf("user batch internal_error request_id=%s type=%s: %v\n%s",
		env.RequestID, env.Type, cause, debug.Stack())
	replyUserBatchSafely(writer, env, func() {
		replyCode(writer, env, shared.CodeInternalError, "internal error", nil)
	})
}

// prepareQueuedUserEnvelope parses one pure user command inside a per-envelope
// recover boundary. Any panic is logged with request_id + stack and answered
// with internal_error without aborting the rest of the batch.
func (c *agentContext) prepareQueuedUserEnvelope(
	writer *safeConn, env shared.Envelope, fallbackConn *safeConn, fallbackLatency *latencyTracker,
) (item queuedUserBatchItem, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			c.replyUserBatchInternalError(writer, env, r)
			item = queuedUserBatchItem{}
			ok = false
		}
	}()
	switch env.Type {
	case shared.TypeAddUser:
		var p shared.AddUserPayload
		if !parseData(writer, env, &p) {
			return queuedUserBatchItem{}, false
		}
		log.Printf("user.add request_id=%s uuid_present=%t clients=%d sync_clients=%t", env.RequestID, p.UUID != "", credentialCount(p.Clients), p.SyncClients)
		if len(p.Nodes) == 0 || (p.UUID == "" && credentialCount(p.Clients) == 0 && !p.SyncClients) {
			replyCode(writer, env, shared.CodeInvalidArgument, "nodes field required", resultOf(0, nil))
			return queuedUserBatchItem{}, false
		}
		return queuedUserBatchItem{
			env:      env,
			mutation: xray.UserMutation{UUID: p.UUID, Clients: p.Clients, Users: p.Users, SyncClients: p.SyncClients, Add: true, Params: p.Nodes},
		}, true
	case shared.TypeRemoveUser:
		var p shared.RemoveUserPayload
		if !parseData(writer, env, &p) {
			return queuedUserBatchItem{}, false
		}
		log.Printf("user.remove request_id=%s uuid_present=%t clients=%d", env.RequestID, p.UUID != "", credentialCount(p.Clients))
		if len(p.Nodes) == 0 || (p.UUID == "" && credentialCount(p.Clients) == 0) {
			replyCode(writer, env, shared.CodeInvalidArgument, "nodes field required", resultOf(0, nil))
			return queuedUserBatchItem{}, false
		}
		return queuedUserBatchItem{
			env:      env,
			mutation: xray.UserMutation{UUID: p.UUID, Clients: p.Clients, Add: false, Params: p.Nodes},
		}, true
	default:
		// Unexpected command type: process via the full single-command path.
		c.executeQueuedCommand(env, fallbackConn, fallbackLatency)
		return queuedUserBatchItem{}, false
	}
}

// executeQueuedCommandBatch coalesces contiguous pure user add/remove commands
// into one Manager.ApplyUserMutations batch: a burst of user changes performs a
// single in-memory config edit, one validation/atomic commit, and reuses the
// shared HotClient long-lived gRPC connection.
//
// It returns false when no connection is available so the queue keeps the
// batch queued for the next Attach instead of silently deleting it.
func (c *agentContext) executeQueuedCommandBatch(envelopes []shared.Envelope, fallbackConn *safeConn, fallbackLatency *latencyTracker) bool {
	if len(envelopes) == 0 {
		return true
	}
	_ = c.syncState()
	writer := c.commandConn
	if writer == nil {
		writer = fallbackConn
	}
	if writer == nil || !writer.active() {
		ids := make([]string, 0, len(envelopes))
		for _, env := range envelopes {
			ids = append(ids, env.RequestID)
		}
		log.Printf("user batch: no active WS session for %d queued user commands request_ids=%v; keeping batch queued",
			len(envelopes), ids)
		return false
	}
	// 权威 SyncClients 已应用到的节点，旧式无代际增量命令必须走单命令路径以返回
	// 显式 CONFLICT，不能被批处理合并绕过代际/过时保护。
	if c.userBatchTouchesAppliedAuthority(envelopes) {
		for _, envelope := range envelopes {
			c.executeQueuedCommand(envelope, fallbackConn, fallbackLatency)
		}
		return true
	}
	if len(envelopes) == 1 || c.mgr == nil {
		for _, envelope := range envelopes {
			c.executeQueuedCommand(envelope, fallbackConn, fallbackLatency)
		}
		return true
	}

	items := make([]queuedUserBatchItem, 0, len(envelopes))
	for _, env := range envelopes {
		if item, ok := c.prepareQueuedUserEnvelope(writer, env, fallbackConn, fallbackLatency); ok {
			items = append(items, item)
		}
	}
	if len(items) == 0 {
		return true
	}
	mutations := make([]xray.UserMutation, len(items))
	for i := range items {
		mutations[i] = items[i].mutation
	}
	var errs []error
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				for _, item := range items {
					c.replyUserBatchInternalError(writer, item.env, r)
				}
			}
		}()
		errs = applyUserBatchFn(c.mgr, mutations)
	}()
	if panicked {
		return true
	}
	for i, item := range items {
		var err error
		if i < len(errs) {
			err = errs[i]
		}
		if err != nil {
			log.Printf("%s failed request_id=%s uuid_present=%t: %v",
				item.env.Type, item.env.RequestID, item.mutation.UUID != "", err)
		}
		replyUserBatchSafely(writer, item.env, func() {
			replyResult(writer, item.env, resultOf(0, nil), err)
		})
	}
	return true
}

// credentialCount 仅统计设备凭据条数用于日志，绝不输出凭据/身份明文。
func credentialCount(clients map[string][]shared.ClientCredential) int {
	total := 0
	for _, list := range clients {
		total += len(list)
	}
	return total
}

// userBatchTouchesAppliedAuthority 报告批次中是否存在作用于已应用权威代际节点的
// 无代际旧式 user.add/remove（AddUser SyncClients=true 已被 isBatchableUserCommand
// 排除；这里只需检查非权威增量）。
func (c *agentContext) userBatchTouchesAppliedAuthority(envelopes []shared.Envelope) bool {
	for _, env := range envelopes {
		switch env.Type {
		case shared.TypeAddUser:
			var payload shared.AddUserPayload
			if json.Unmarshal(env.Data, &payload) == nil && !payload.SyncClients && payload.SyncGeneration == 0 &&
				nodesHaveAppliedSync(c, payload.Nodes) {
				return true
			}
		case shared.TypeRemoveUser:
			var payload shared.RemoveUserPayload
			if json.Unmarshal(env.Data, &payload) == nil && nodesHaveAppliedSync(c, payload.Nodes) {
				return true
			}
		}
	}
	return false
}
