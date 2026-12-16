package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"lattix/shared"
)

const panelStateHeader = "X-Lattix-Panel-State"

var errAuthenticationRejected = errors.New("panel rejected credentials")
var errPanelDraining = errors.New("panel temporarily unavailable")
var errPanelFaulted = errors.New("panel is faulted")
var errPanelUnavailable = errPanelFaulted // 兼容旧引用：明确 faulted 503 走低频退避

type runtimeSettings struct {
	mu              sync.RWMutex
	value           shared.AgentSettings
	panelInstanceID string
	appliedRevision int64
	lastApplyError  string
	changed         chan struct{}
}

func newRuntimeSettings(document shared.AgentSettingsDocument) *runtimeSettings {
	r := &runtimeSettings{
		value:   shared.DefaultAgentSettings(),
		changed: make(chan struct{}),
	}
	if document.Validate() == nil {
		r.value = document.Agent
		r.panelInstanceID = document.Panel.InstanceID
		r.appliedRevision = document.Agent.Revision
	}
	return r
}

func (r *runtimeSettings) snapshot() (shared.AgentSettings, string, int64, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.value, r.panelInstanceID, r.appliedRevision, r.lastApplyError
}

func (r *runtimeSettings) apply(document shared.AgentSettingsDocument) {
	r.mu.Lock()
	r.value = document.Agent
	r.panelInstanceID = document.Panel.InstanceID
	r.appliedRevision = document.Agent.Revision
	r.lastApplyError = ""
	changed := r.changed
	r.changed = make(chan struct{})
	r.mu.Unlock()
	close(changed)
}

func (r *runtimeSettings) fail(message string) {
	r.mu.Lock()
	r.lastApplyError = message
	r.mu.Unlock()
}

func (r *runtimeSettings) resetForPanelRebind() {
	r.mu.Lock()
	r.value = shared.DefaultAgentSettings()
	r.panelInstanceID = ""
	r.appliedRevision = 0
	r.lastApplyError = ""
	changed := r.changed
	r.changed = make(chan struct{})
	r.mu.Unlock()
	close(changed)
}

func (r *runtimeSettings) waitInterval(done <-chan struct{}, interval func(shared.AgentSettings) time.Duration) bool {
	for {
		r.mu.RLock()
		settings := r.value
		changed := r.changed
		r.mu.RUnlock()
		timer := time.NewTimer(interval(settings))
		select {
		case <-timer.C:
			return true
		case <-changed:
			if !timer.Stop() {
				<-timer.C
			}
		case <-done:
			if !timer.Stop() {
				<-timer.C
			}
			return false
		}
	}
}

func reconnectDelay(settings shared.AgentSettings, failures int, closeCode int) time.Duration {
	if closeCode == websocket.CloseServiceRestart {
		return time.Duration(200+rand.Intn(301)) * time.Millisecond
	}
	if settings.Reconnect.Mode == shared.ReconnectModeLimited &&
		failures > settings.Reconnect.MaxRetries {
		return 5 * time.Minute
	}
	delay := 500 * time.Millisecond
	for i := 1; i < failures && delay < 30*time.Second; i++ {
		delay *= 2
	}
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	// Full delay with ±20% jitter.
	factor := 0.8 + rand.Float64()*0.4
	return time.Duration(float64(delay) * factor)
}

// nextReconnectDelay 统一计算一次断连后的重连等待：
//   - CloseServiceRestart(1012) 始终走 200–500ms 快速重连，不被 lifecycleHint 覆盖；
//   - Panel 明确 faulted 503 走 30–90s 低频退避；
//   - draining / 普通反代 503 走 1–3s 短退避（带 jitter），不被旧 lifecycle 提示覆盖；
//   - 其余网络错误可叠加 Panel lifecycle 的 updating/faulted 退避提示。
func nextReconnectDelay(err error, settings shared.AgentSettings, failures int, observed shared.PanelLifecycleSnapshot) time.Duration {
	closeCode := websocketCloseCode(err)
	if closeCode == websocket.CloseServiceRestart {
		return reconnectDelay(settings, failures, closeCode)
	}
	delay := reconnectDelay(settings, failures, closeCode)
	if errors.Is(err, errPanelDraining) {
		return drainingRetryDelay()
	}
	if errors.Is(err, errPanelFaulted) {
		delay = unavailableRetryDelay()
	}
	if observed.RetryPolicy.MinMS > 0 {
		delay = lifecycleRetryDelay(observed, delay)
	}
	return delay
}

func authenticationRejected(err error) bool {
	return errors.Is(err, errAuthenticationRejected)
}

func explicitAuthenticationRejection(response *http.Response) bool {
	if response == nil || response.Body == nil {
		return false
	}
	if response.StatusCode != http.StatusForbidden || response.Header.Get("X-Lattix-Protocol") != "1" {
		return false
	}
	// Tolerant decode: newer Panel versions may add optional fields to the
	// rejection envelope; unknown fields must never hide an auth rejection.
	decoder := json.NewDecoder(io.LimitReader(response.Body, 64<<10))
	var envelope shared.Envelope
	if err := decoder.Decode(&envelope); err != nil || envelope.Validate() != nil {
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return false
	}
	return envelope.Kind == shared.KindResponse &&
		envelope.Type == shared.TypeSessionOpen &&
		envelope.Code == shared.CodeAuthInvalidCredentials
}

func panelTemporarilyUnavailable(response *http.Response) bool {
	if response == nil || response.StatusCode != http.StatusServiceUnavailable {
		return false
	}
	return true
}

// panelFaultedResponse 区分 Panel 明确的 faulted 503 与 draining/普通反代 503：
// 要求受信任的 X-Lattix-Protocol 协议头 + faulted 状态头（兼容旧面板的结构化 body
// 文案 "panel is unavailable"）；普通反代 503 没有协议头，归类为短退避。
func panelFaultedResponse(response *http.Response) bool {
	if response == nil || response.StatusCode != http.StatusServiceUnavailable {
		return false
	}
	if response.Header.Get("X-Lattix-Protocol") != "1" {
		return false
	}
	if state := response.Header.Get(panelStateHeader); state != "" {
		return state == shared.PanelStateFaulted
	}
	if response.Body == nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	response.Body = io.NopCloser(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var envelope shared.Envelope
	if err := decoder.Decode(&envelope); err != nil || envelope.Validate() != nil {
		return false
	}
	return envelope.Kind == shared.KindResponse && envelope.Type == shared.TypeSessionOpen &&
		envelope.Code == shared.CodeServiceUnavailable && envelope.Message == "panel is unavailable"
}

// handshakeErrorDescription 把非 101 响应的状态行与 Location 摘要进日志：
// "bad handshake" 本身无法区分路径错误（307/404）与中间设备应答（代理 403/502 等）。
func handshakeErrorDescription(response *http.Response) string {
	if response == nil {
		return ""
	}
	detail := response.Status
	if location := response.Header.Get("Location"); location != "" {
		detail += " (Location: " + location + ")"
	}
	return detail
}

// normalizePanelWS 规整 -panel 地址：清理路径中的重复/结尾斜杠并去掉查询与片段。
// 面板地址多带一个尾斜杠会拼出 //api/agent/ws，Go ServeMux 对其返回 307 而
// gorilla 不跟随重定向，表现为永久 bad handshake；拨号前静默修正。
func normalizePanelWS(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw // 保留原值，让拨号错误贴近原始输入
	}
	u.Path = path.Clean("/" + u.Path)
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func unavailableRetryDelay() time.Duration {
	return 30*time.Second + time.Duration(rand.Int63n(int64(60*time.Second)+1))
}

// drainingRetryDelay 是 draining/普通反代 503 的短退避（1–3s，带 jitter）。
func drainingRetryDelay() time.Duration {
	return time.Second + time.Duration(rand.Int63n(int64(2*time.Second)+1))
}

func lifecycleRetryDelay(observed shared.PanelLifecycleSnapshot, fallback time.Duration) time.Duration {
	if observed.State != shared.PanelStateUpdating && observed.State != shared.PanelStateFaulted {
		return fallback
	}
	minDelay := time.Duration(observed.RetryPolicy.MinMS) * time.Millisecond
	maxDelay := time.Duration(observed.RetryPolicy.MaxMS) * time.Millisecond
	if minDelay < time.Second {
		minDelay = time.Second
	}
	if maxDelay > 5*time.Minute {
		maxDelay = 5 * time.Minute
	}
	if maxDelay < minDelay {
		return fallback
	}
	if maxDelay == minDelay {
		return minDelay
	}
	return minDelay + time.Duration(rand.Int63n(int64(maxDelay-minDelay)+1))
}

func websocketCloseCode(err error) int {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return closeErr.Code
	}
	return 0
}

// installToken 解析安装期 bootstrap token：显式 -token 优先；flag 为空时回退
// LATTIX_TOKEN 环境变量（systemd EnvironmentFile / 用户态守护脚本注入路径），
// 使 token 不经进程 argv 暴露（ps 对本机所有用户可见）。
func installToken(flagToken string) string {
	if flagToken != "" {
		return flagToken
	}
	return os.Getenv("LATTIX_TOKEN")
}

func selectInitialToken(stored, install string) string {
	if install == "" {
		return stored
	}
	incoming, incomingErr := shared.ParseCredential(install)
	current, currentErr := shared.ParseCredential(stored)
	if incomingErr == nil && currentErr == nil &&
		incoming.PanelInstanceID == current.PanelInstanceID &&
		incoming.Epoch == current.Epoch {
		return stored
	}
	return install
}
