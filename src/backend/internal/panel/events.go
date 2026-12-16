package panel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"lattix/backend/internal/store"
	"lattix/backend/internal/ws"
	"lattix/shared"
)

// 核心资源域（EventBroker 仅维护这些 topic 的单调递增版本号）。
const (
	EventTopicServers = "servers"
	EventTopicChains  = "chains"
	EventTopicUsers   = "users"
	EventTopicGroups  = "groups"
	EventTopicPanel   = "panel"
	EventTopicStats   = "stats"
)

var coreEventTopics = []string{
	EventTopicServers,
	EventTopicChains,
	EventTopicUsers,
	EventTopicGroups,
	EventTopicPanel,
	EventTopicStats,
}

const (
	defaultMaxEventSubscribers = 32
	defaultSSEKeepalive        = 25 * time.Second
	sseWriteDeadline           = 15 * time.Second
	presenceWatchInterval      = time.Second
)

// Event 是推送给 SSE 客户端的精简版本事件（仅 topic 与版本号，不携带业务载荷）。
type Event struct {
	Topic   string `json:"topic"`
	Version uint64 `json:"version"`
}

// EventBroker 维护核心资源域的单调递增版本号与 SSE 订阅者集合。
// 广播对发布方永不阻塞：每个订阅者只保留「各 topic 最新待发送版本」，
// 慢客户端/背压时旧版本被合并丢弃（notify 信号槽容量 1），内存占用与订阅数线性有界。
type EventBroker struct {
	mu             sync.Mutex
	versions       map[string]uint64
	subscribers    map[*eventSubscriber]struct{}
	maxSubscribers int
}

type eventSubscriber struct {
	notify  chan struct{}
	pending map[string]uint64
}

// NewEventBroker 创建资源版本广播器；maxSubscribers <= 0 时使用默认上限。
func NewEventBroker(maxSubscribers int) *EventBroker {
	if maxSubscribers <= 0 {
		maxSubscribers = defaultMaxEventSubscribers
	}
	versions := make(map[string]uint64, len(coreEventTopics))
	for _, topic := range coreEventTopics {
		versions[topic] = 0
	}
	return &EventBroker{
		versions:       versions,
		subscribers:    make(map[*eventSubscriber]struct{}),
		maxSubscribers: maxSubscribers,
	}
}

func newEventBroker() *EventBroker { return NewEventBroker(defaultMaxEventSubscribers) }

// Publish 递增给定资源域的版本号并通知所有订阅者；未知 topic 被忽略。
func (b *EventBroker) Publish(topics ...string) {
	if b == nil || len(topics) == 0 {
		return
	}
	b.mu.Lock()
	updates := make(map[string]uint64, len(topics))
	for _, topic := range topics {
		if topic == "" {
			continue
		}
		if _, ok := b.versions[topic]; !ok {
			continue
		}
		if _, dup := updates[topic]; dup {
			continue
		}
		b.versions[topic]++
		updates[topic] = b.versions[topic]
	}
	if len(updates) == 0 {
		b.mu.Unlock()
		return
	}
	for sub := range b.subscribers {
		for topic, version := range updates {
			sub.pending[topic] = version
		}
		select {
		case sub.notify <- struct{}{}:
		default:
			// notify 槽已满：已有待处理唤醒信号，版本已在 pending 中合并。
		}
	}
	b.mu.Unlock()
}

// Version 返回指定资源域当前版本号。
func (b *EventBroker) Version(topic string) uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.versions[topic]
}

// Snapshot 返回所有核心资源域当前版本号的副本。
func (b *EventBroker) Snapshot() map[string]uint64 {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]uint64, len(b.versions))
	for topic, version := range b.versions {
		out[topic] = version
	}
	return out
}

// SubscriberCount 返回当前活跃 SSE 订阅数。
func (b *EventBroker) SubscriberCount() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subscribers)
}

// SubscribeWithSnapshot 原子地登记订阅并获取当前版本快照；超过连接上限返回 false。
func (b *EventBroker) SubscribeWithSnapshot() (*eventSubscriber, map[string]uint64, bool) {
	if b == nil {
		return nil, nil, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.subscribers) >= b.maxSubscribers {
		return nil, nil, false
	}
	sub := &eventSubscriber{
		notify:  make(chan struct{}, 1),
		pending: make(map[string]uint64, len(coreEventTopics)),
	}
	b.subscribers[sub] = struct{}{}
	snapshot := make(map[string]uint64, len(b.versions))
	for topic, version := range b.versions {
		snapshot[topic] = version
	}
	return sub, snapshot, true
}

// Subscribe 登记订阅并丢弃快照（测试/调用方自行读取 Snapshot 场景）。
func (b *EventBroker) Subscribe() (*eventSubscriber, bool) {
	sub, _, ok := b.SubscribeWithSnapshot()
	return sub, ok
}

// Unsubscribe 移除订阅并清空挂起版本；重复调用幂等。
func (b *EventBroker) Unsubscribe(sub *eventSubscriber) {
	if b == nil || sub == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.subscribers, sub)
	clear(sub.pending)
}

// drainPending 在锁内取出并按 topic 排序清空订阅者的合并待发事件。
func (b *EventBroker) drainPending(sub *eventSubscriber) []Event {
	if b == nil || sub == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(sub.pending) == 0 {
		return nil
	}
	topics := make([]string, 0, len(sub.pending))
	for topic := range sub.pending {
		topics = append(topics, topic)
	}
	sort.Strings(topics)
	events := make([]Event, 0, len(topics))
	for _, topic := range topics {
		events = append(events, Event{Topic: topic, Version: sub.pending[topic]})
		delete(sub.pending, topic)
	}
	return events
}

// eventBroker 惰性返回面板广播器（兼容测试直接构造零值 Server）。
func (s *Server) eventBroker() *EventBroker {
	s.eventsOnce.Do(func() {
		if s.events == nil {
			s.events = newEventBroker()
		}
	})
	return s.events
}

// publishResourceChange 递增资源域版本并异步通知 SSE 订阅者。
func (s *Server) publishResourceChange(topics ...string) {
	if len(topics) == 0 {
		return
	}
	s.eventBroker().Publish(topics...)
}

// NotifyResourceChange 供写操作与外部状态变化回调复用：递增并广播资源域版本。
func (s *Server) NotifyResourceChange(topics ...string) {
	s.publishResourceChange(topics...)
}

// NotifyAgentPresence 供 Agent 上下线回调即时通知服务器/链路状态变化。
func (s *Server) NotifyAgentPresence(_ int64, _ bool) {
	s.publishResourceChange(EventTopicServers, EventTopicChains)
}

func (s *Server) sseKeepaliveInterval() time.Duration {
	if s.sseKeepalive > 0 {
		return s.sseKeepalive
	}
	return defaultSSEKeepalive
}

func (s *Server) sseWriteTimeoutInterval() time.Duration {
	if s.sseWriteTimeout > 0 {
		return s.sseWriteTimeout
	}
	return sseWriteDeadline
}

// handleEvents 实现需鉴权的 GET /api/events SSE 端点：
// 建连即回发当前版本快照并 flush，随后按订阅推送精简版本事件，每 25s 注释心跳，
// 客户端断开即退订。循环内不持 broker 锁，写失败立即退出，无额外 goroutine 泄漏。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeProtocolError(w, http.StatusInternalServerError, "streaming is not supported")
		return
	}
	broker := s.eventBroker()
	sub, snapshot, ok := broker.SubscribeWithSnapshot()
	if !ok {
		writeProtocolError(w, http.StatusServiceUnavailable, "too many event stream subscribers")
		return
	}
	defer broker.Unsubscribe(sub)

	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache, no-transform")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// 生产 http.Server 设置了全局 WriteTimeout=2m，会截断 SSE 长连接；建连后立即清除，
	// 改为每次写出前设置短滚动写期限（防慢客户端阻塞），写出并 flush 后再次清除。
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	snapshotJSON, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	if !writeSSEWithDeadline(rc, flusher, s.sseWriteTimeoutInterval(), func() error {
		return writeSSEFrame(w, "snapshot", snapshotJSON)
	}) {
		return
	}

	ticker := time.NewTicker(s.sseKeepaliveInterval())
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.notify:
			events := broker.drainPending(sub)
			for _, event := range events {
				payload, err := json.Marshal(event)
				if err != nil {
					return
				}
				if !writeSSEWithDeadline(rc, flusher, s.sseWriteTimeoutInterval(), func() error {
					return writeSSEFrame(w, "version", payload)
				}) {
					return
				}
			}
		case <-ticker.C:
			if !writeSSEWithDeadline(rc, flusher, s.sseWriteTimeoutInterval(), func() error {
				_, err := io.WriteString(w, ": keepalive\n\n")
				return err
			}) {
				return
			}
		}
	}
}

// writeSSEWithDeadline 在短滚动写期限内写出并 flush，随后清除写期限（避免期限残留到
// 下一次心跳间隙）；写期限不可用的 ResponseWriter（如 httptest.ResponseRecorder）上忽略错误。
func writeSSEWithDeadline(
	rc *http.ResponseController,
	flusher http.Flusher,
	timeout time.Duration,
	write func() error,
) bool {
	_ = rc.SetWriteDeadline(time.Now().Add(timeout))
	err := write()
	if err == nil {
		flusher.Flush()
	}
	_ = rc.SetWriteDeadline(time.Time{})
	return err == nil
}

func writeSSEFrame(w io.Writer, event string, data []byte) error {
	if event != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", event); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "data: %s\n\n", data)
	return err
}

// eventTopicsForWritePath 按写 RPC 路径前缀映射受影响资源域；空表示无需广播。
func eventTopicsForWritePath(path string) []string {
	switch {
	case path == "/api/server/parse-link",
		path == "/api/chain/orchestration-template/preview",
		path == "/api/setting/test-alerts":
		return nil
	case strings.HasPrefix(path, "/api/server/"), strings.HasPrefix(path, "/api/server-test/"):
		return []string{EventTopicServers}
	case strings.HasPrefix(path, "/api/chain/"):
		if path == "/api/chain/reset-traffic" {
			return []string{EventTopicChains, EventTopicStats}
		}
		return []string{EventTopicChains, EventTopicUsers}
	case strings.HasPrefix(path, "/api/user/"):
		if path == "/api/user/reset-traffic" {
			return []string{EventTopicUsers, EventTopicStats}
		}
		return []string{EventTopicUsers}
	case strings.HasPrefix(path, "/api/link-group/"):
		return []string{EventTopicGroups, EventTopicUsers}
	case strings.HasPrefix(path, "/api/subscription/"):
		return []string{EventTopicUsers}
	case strings.HasPrefix(path, "/api/external-subscription/"):
		return []string{EventTopicUsers, EventTopicGroups}
	case strings.HasPrefix(path, "/api/node/"):
		return []string{EventTopicChains, EventTopicServers}
	case strings.HasPrefix(path, "/api/provider/"), strings.HasPrefix(path, "/api/exchange-rate/"):
		return []string{EventTopicServers}
	case strings.HasPrefix(path, "/api/setting/"):
		return []string{EventTopicPanel, EventTopicServers}
	case strings.HasPrefix(path, "/api/panel/"):
		return []string{EventTopicPanel}
	case strings.HasPrefix(path, "/api/log/"):
		return []string{EventTopicStats, EventTopicPanel}
	default:
		return nil
	}
}

type serverPresenceSnapshot struct {
	connectionState string
	configDrift     bool
}

type presenceTracker struct {
	mu          sync.Mutex
	initialized bool
	states      map[int64]serverPresenceSnapshot
}

// watchAgentPresence 是 SSE 活跃时的轻量状态巡检兜底：Agent 上下线与配置漂移
// 变化没有统一写 RPC 钩子，订阅者在线时按秒比对连接态快照并广播版本号；
// 无 SSE 订阅者时零查询开销。
func (s *Server) watchAgentPresence(ctx context.Context) error {
	if s.st == nil || s.req == nil {
		return nil
	}
	if s.eventBroker().SubscriberCount() == 0 {
		return nil
	}
	servers, err := s.st.ListServers(ctx)
	if err != nil {
		return err
	}
	current := make(map[int64]serverPresenceSnapshot, len(servers))
	for _, srv := range servers {
		current[srv.ID] = serverPresenceSnapshot{
			connectionState: s.serverConnectionState(srv),
			configDrift:     srv.ConfigDrift,
		}
	}
	s.presence.mu.Lock()
	changed := false
	if s.presence.initialized {
		if len(s.presence.states) != len(current) {
			changed = true
		} else {
			for id, state := range current {
				if s.presence.states[id] != state {
					changed = true
					break
				}
			}
		}
	}
	s.presence.states = current
	s.presence.initialized = true
	s.presence.mu.Unlock()
	if changed {
		s.publishResourceChange(EventTopicServers, EventTopicChains)
	}
	return nil
}

// serverConnectionState 与 serverDTO 的连接态判定链保持一致（hub 连接快照优先）。
func (s *Server) serverConnectionState(srv store.Server) string {
	connection := ws.ConnectionSnapshot{State: shared.ConnectionStateNeverConnected}
	if srv.LastConnectedAt != nil {
		connection.State = shared.ConnectionStateOffline
	}
	if srv.IsExternal() {
		return shared.ConnectionStateExternal
	}
	if reader, ok := s.req.(interface {
		ConnectionState(int64, bool) ws.ConnectionSnapshot
	}); ok {
		connection = reader.ConnectionState(srv.ID, srv.LastConnectedAt != nil)
	} else if s.req != nil && s.req.IsOnline(srv.ID) {
		connection.State = shared.ConnectionStateOnline
	}
	return connection.State
}
