package main

import (
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"sync"

	"github.com/gorilla/websocket"

	"lattix/agent/internal/state"
	"lattix/shared"
)

// Upgrade execution outlives individual WebSockets. Attachments publish the
// current operation state and route its receipt through the current session.
// A new process starts online; a reconnect in this process remains updating.
type agentUpgradeTracker struct {
	mu         sync.Mutex
	state      string
	request    shared.Envelope
	conn       *safeConn
	saveStatus func(bool, string, error)
	attachment uint64
	results    *commandResultStore
}

func newAgentUpgradeTracker() *agentUpgradeTracker {
	return &agentUpgradeTracker{state: state.ConnStateOnline}
}

func (u *agentUpgradeTracker) attach(sc *safeConn, saveStatus func(bool, string, error)) (uint64, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.attachment++
	u.conn, u.saveStatus = sc, saveStatus
	return u.attachment, u.reportLocked()
}

func (u *agentUpgradeTracker) detach(attachment uint64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.attachment == attachment {
		u.conn = nil
		u.saveStatus = nil
	}
}

func (u *agentUpgradeTracker) reportLocked() error {
	if u.conn == nil {
		return nil
	} // Replayed when the next session attaches.
	requestID, traceID := u.request.RequestID, u.request.TraceID
	if requestID == "" {
		requestID = shared.NewMessageID()
		traceID = requestID
	}
	if err := u.conn.writeJSON(shared.Envelope{Kind: shared.KindEvent, Type: shared.TypeAgentLifecycleChanged,
		RequestID: requestID, TraceID: traceID, Data: mustJSON(shared.AgentLifecyclePayload{State: u.state})}); err != nil {
		return err
	}
	if u.saveStatus != nil {
		u.saveStatus(true, u.state, nil)
	}
	return nil
}

func (u *agentUpgradeTracker) begin(env shared.Envelope) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.conn == nil {
		return errors.New("agent upgrade has no active session")
	}
	previous := u.state
	u.state, u.request = state.ConnStateUpdating, env
	if err := u.reportLocked(); err != nil {
		u.state = previous
		return err
	}
	return nil
}

func (u *agentUpgradeTracker) complete(env shared.Envelope, upgraded bool, applyErr error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	code, message := shared.CodeOK, ""
	if applyErr != nil {
		code, message = shared.CodeInternalError, applyErr.Error()
	}
	data := resultOf(0, nil)
	var response shared.Envelope
	if u.results != nil {
		rec, _, err := u.results.Record(env, code, message, data)
		if err != nil {
			log.Printf("agent.upgrade persist result: %v", err)
			response = shared.Envelope{
				Kind: shared.KindResponse, Type: env.Type, RequestID: env.RequestID, TraceID: env.TraceID,
				Code: code, Message: message, Data: mustJSON(data),
			}
		} else {
			response = rec.Envelope()
		}
	} else {
		response = shared.Envelope{
			Kind: shared.KindResponse, Type: env.Type, RequestID: env.RequestID, TraceID: env.TraceID,
			Code: code, Message: message, Data: mustJSON(data),
		}
	}
	delivered := false
	if u.results != nil && u.results.hasActive() {
		if err := u.results.Deliver(response); err != nil {
			log.Printf("reply %s: %v", env.Type, err)
		} else {
			delivered = true
		}
	} else if u.conn != nil {
		if err := u.conn.writeJSON(response); err != nil {
			log.Printf("reply %s: %v", env.Type, err)
		} else {
			delivered = true
			if u.results != nil {
				_ = u.results.MarkDelivered(env.RequestID)
			}
		}
	}
	if !delivered && u.results != nil {
		// 结果已持久化，当前无活跃连接时为未送达，重连后由 Attach 自动补发。
		log.Printf("agent.upgrade request_id=%s result persisted for replay on next session", env.RequestID)
	}
	if applyErr != nil || !upgraded {
		u.state = state.ConnStateOnline
		if err := u.reportLocked(); err != nil {
			log.Printf("agent.upgrade report online: %v", err)
		}
	}
}

// replayStored 若同一 request_id 已有持久化结果则直接补发并返回 true；不重复下载/替换，
// force=true 对同一 request_id 同样幂等。
func (u *agentUpgradeTracker) replayStored(request shared.Envelope) bool {
	u.mu.Lock()
	if u.results == nil {
		u.mu.Unlock()
		return false
	}
	rec, ok := u.results.Lookup(request.RequestID, request.Type)
	if !ok {
		u.mu.Unlock()
		return false
	}
	conn := u.conn
	u.mu.Unlock()
	if u.results.hasActive() {
		if err := u.results.Deliver(rec.Envelope()); err != nil {
			log.Printf("replay agent.upgrade result request_id=%s: %v", request.RequestID, err)
		}
	} else if conn != nil {
		if err := conn.writeJSON(rec.Envelope()); err != nil {
			log.Printf("replay agent.upgrade result request_id=%s: %v", request.RequestID, err)
		} else {
			_ = u.results.MarkDelivered(request.RequestID)
		}
	}
	return true
}

// gracefulClose 在进程退出前向 Panel 发送明确的 WS Close（1012 ServiceRestart），
// 避免直接断 TCP 被 Panel 记作 invalid protocol message。
func (u *agentUpgradeTracker) gracefulClose(code int, reason string) {
	u.mu.Lock()
	conn := u.conn
	u.mu.Unlock()
	if conn == nil {
		return
	}
	if err := conn.writeClose(code, reason); err != nil {
		log.Printf("agent.upgrade graceful close: %v", err)
	}
}

// Successful replacement stays updating until the new process attaches.
func performAgentUpgrade(u *agentUpgradeTracker, env shared.Envelope, apply func() (bool, error), restart func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic recovered in agent upgrade request_id=%s: %v\n%s", env.RequestID, r, debug.Stack())
			u.complete(env, false, fmt.Errorf("agent upgrade panic: %v", r))
		}
	}()
	if u.replayStored(env) {
		log.Printf("agent.upgrade request_id=%s replayed persisted result (skip duplicate apply)", env.RequestID)
		return
	}
	if err := u.begin(env); err != nil {
		log.Printf("agent.upgrade report updating: %v", err)
		return
	}
	upgraded, err := apply()
	u.complete(env, upgraded, err)
	if err != nil || !upgraded {
		return
	}
	u.gracefulClose(websocket.CloseServiceRestart, "agent upgrade")
	log.Printf("upgrade_agent: 二进制已替换，发送 Close 1012 后退出等待服务管理器拉起")
	restart()
}
