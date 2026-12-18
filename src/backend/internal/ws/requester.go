// Package ws 实现 Agent 控制通道端点（设计文档 §5）：
// Agent 携带服务器 token 拨出至 /api/agent/ws，Backend 永不主动外连 Agent。
package ws

import (
	"context"
	"errors"
	"fmt"

	"lattix/shared"
)

// ErrOffline 表示目标服务器当前不在线（无 WS 连接，§5 在线状态由连接存在性推导）。
var ErrOffline = errors.New("ws: agent offline")
var ErrDraining = errors.New("ws: hub draining")
var ErrAuthentication = errors.New("ws: authentication failed")

// ErrBackpressure 表示目标连接发送队列暂满：调用方应保留待发内容并在收到
// 回执或下一次触发时重试，而不是把连接直接踢断（RC1）。
var ErrBackpressure = errors.New("ws: send queue busy")

// ErrFrameTooLarge 表示序列化后的帧超过对端读上限，发送前即拒绝，避免对端
// 触发 ErrReadLimit 后断开并反复重放（RC2）。
var ErrFrameTooLarge = errors.New("ws: frame exceeds maximum message size")

// MaxMessageBytes 是未协商分片能力时单条消息的硬上限（1MiB）。
const MaxMessageBytes = 1 << 20

func frameTooLargeError(size, limit int) error {
	return fmt.Errorf("%w: %d bytes > %d bytes", ErrFrameTooLarge, size, limit)
}

// FrameTooLargeError 导出构造帧超限诊断错误（供 dispatch 发送端统一判定复用）。
func FrameTooLargeError(size, limit int) error {
	return frameTooLargeError(size, limit)
}

// FrameChunkCapabilityProvider 由支持能力协商的 Requester 实现，供 dispatch
// 按目标连接协商上限判定大命令（1MiB vs 16MiB）。
type FrameChunkCapabilityProvider interface {
	SupportsFrameChunk(serverID int64) bool
}

// AgentRequester 描述 Backend 通过 WebSocket 向 Agent 发起 RPC 的能力。
type AgentRequester interface {
	// Send 向指定服务器投递一个信封；不在线时返回 ErrOffline。
	Send(ctx context.Context, serverID int64, env shared.Envelope) error
	// IsOnline 报告服务器当前是否有活跃连接。
	IsOnline(serverID int64) bool
}

type AuthResult struct {
	ServerID     int64
	Reconnect    bool
	Capabilities shared.Capabilities
}

type OpenSessionResult struct {
	IssuedToken string
	ExchangeID  string
}

// Authenticator validates the HTTP Upgrade credential and completes the
// application session after the WebSocket has been established.
type Authenticator interface {
	AuthenticateToken(ctx context.Context, token string) (AuthResult, error)
	OpenSession(ctx context.Context, auth AuthResult, p shared.SessionOpenPayload, remoteAddr string) (OpenSessionResult, error)
	CommitCredential(ctx context.Context, serverID int64, exchangeID string) error
}
