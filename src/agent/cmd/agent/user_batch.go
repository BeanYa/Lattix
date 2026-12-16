package main

import (
	"log"

	"lattix/agent/internal/xray"
	"lattix/shared"
)

// executeQueuedCommandBatch coalesces contiguous pure user add/remove commands
// into one Manager.ApplyUserMutations batch: a burst of user changes performs a
// single in-memory config edit, one validation/atomic commit, and reuses the
// shared HotClient long-lived gRPC connection.
func (c *agentContext) executeQueuedCommandBatch(envelopes []shared.Envelope, fallbackConn *safeConn, fallbackLatency *latencyTracker) {
	if len(envelopes) == 0 {
		return
	}
	if len(envelopes) == 1 || c.mgr == nil {
		for _, envelope := range envelopes {
			c.executeQueuedCommand(envelope, fallbackConn, fallbackLatency)
		}
		return
	}
	writer := c.commandConn
	if writer == nil {
		writer = fallbackConn
	}
	if writer == nil {
		log.Printf("user batch: no active connection for %d queued user commands", len(envelopes))
		return
	}
	mutations := make([]xray.UserMutation, 0, len(envelopes))
	envs := make([]shared.Envelope, 0, len(envelopes))
	for _, env := range envelopes {
		switch env.Type {
		case shared.TypeAddUser:
			var p shared.AddUserPayload
			if !parseData(writer, env, &p) {
				continue
			}
			log.Printf("user.add request_id=%s uuid=%s", env.RequestID, p.UUID)
			if len(p.Nodes) == 0 {
				replyCode(writer, env, shared.CodeInvalidArgument, "nodes field required", resultOf(0, nil))
				continue
			}
			mutations = append(mutations, xray.UserMutation{UUID: p.UUID, Add: true, Params: p.Nodes})
			envs = append(envs, env)
		case shared.TypeRemoveUser:
			var p shared.RemoveUserPayload
			if !parseData(writer, env, &p) {
				continue
			}
			log.Printf("user.remove request_id=%s uuid=%s", env.RequestID, p.UUID)
			if len(p.Nodes) == 0 {
				replyCode(writer, env, shared.CodeInvalidArgument, "nodes field required", resultOf(0, nil))
				continue
			}
			mutations = append(mutations, xray.UserMutation{UUID: p.UUID, Add: false, Params: p.Nodes})
			envs = append(envs, env)
		default:
			c.executeQueuedCommand(env, fallbackConn, fallbackLatency)
		}
	}
	if len(mutations) == 0 {
		return
	}
	errs := c.mgr.ApplyUserMutations(mutations)
	for i, env := range envs {
		err := errs[i]
		if err != nil {
			log.Printf("%s failed request_id=%s uuid=%s: %v", env.Type, env.RequestID, mutations[i].UUID, err)
		}
		replyResult(writer, env, resultOf(0, nil), err)
	}
}
