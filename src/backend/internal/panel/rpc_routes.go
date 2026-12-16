package panel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"

	"lattix/backend/internal/logging"
	"lattix/backend/internal/store"
	"lattix/backend/internal/sub"
	"lattix/shared"
)

const defaultRPCBodyLimit = int64(1 << 20)

type rpcRouteOptions struct {
	Auth           bool
	CSRF           bool
	Idempotent     bool
	LogPolicy      logging.LogPolicy
	Debug          bool // 轮询/状态类：成功请求记录为 debug 级别
	AllowedQuery   []string
	SafeBodyFields []string
	BodyLimit      int64
	SameOrigin     bool
	ETag           bool // 高频只读列表：基于响应 data 计算弱 ETag 并支持 If-None-Match → 304
	Stream         bool // 流式响应（SSE）：跳过 gzip 缓冲包装，保证实时 flush
}

func (s *Server) registerRPC(
	mux *http.ServeMux,
	method, path string,
	options rpcRouteOptions,
	handler http.HandlerFunc,
) {
	pattern := method + " " + path
	if options.LogPolicy == "" {
		options.LogPolicy = logging.LogFull
	}
	s.routePolicies[pattern] = options.LogPolicy
	s.debugRoutes[pattern] = options.Debug

	wrapped := handler
	if method == http.MethodPost {
		if topics := eventTopicsForWritePath(path); len(topics) > 0 {
			wrapped = s.broadcastWriteSuccess(topics, wrapped)
		}
	}
	if options.Idempotent {
		wrapped = s.requireIdempotency(pattern, wrapped)
	}
	if options.CSRF {
		wrapped = s.requireCSRF(wrapped)
	}
	if options.Auth {
		wrapped = s.requireAuth(wrapped)
	}
	if options.SameOrigin {
		wrapped = s.requireSameOrigin(wrapped)
	}
	if method == http.MethodPost {
		limit := options.BodyLimit
		if limit <= 0 {
			limit = defaultRPCBodyLimit
		}
		wrapped = validateRPCJSON(limit, options.SafeBodyFields, wrapped)
	} else {
		wrapped = validateRPCQuery(options.AllowedQuery, wrapped)
	}
	if options.ETag {
		wrapped = s.withETag(wrapped)
	}
	// 轻量 gzip 响应压缩：仅对 /api JSON/文本 >2KB 且 Accept-Encoding 含 gzip 生效；
	// 跳过 WebSocket Upgrade 与已压缩/二进制响应（logging rpc 接口由包装器转发）。
	// 流式 SSE 路由必须绕过 gzip 缓冲，否则事件会被压缩包装器积压无法实时 flush。
	if !options.Stream {
		wrapped = sub.GzipMiddleware(wrapped).ServeHTTP
	}
	mux.HandleFunc(pattern, wrapped)
	// 同一路径可能注册多个方法（如 GET/POST /api/setting/sub）：裸路径 405 回退只注册一次。
	if s.methodFallbacks == nil {
		s.methodFallbacks = map[string]bool{}
	}
	if !s.methodFallbacks[path] {
		s.methodFallbacks[path] = true
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Allow", method)
			writeProtocolError(w, http.StatusMethodNotAllowed, "method not allowed")
		})
	}
}

// LogPolicy 返回服务端路由注册时声明的请求日志策略。
func (s *Server) LogPolicy(r *http.Request) logging.LogPolicy {
	if policy, ok := s.routePolicies[r.Pattern]; ok {
		return policy
	}
	return logging.LogFull
}

// DebugRoute 返回路由是否为轮询/状态类（成功请求记录为 debug 级别）。
func (s *Server) DebugRoute(r *http.Request) bool {
	return s.debugRoutes[r.Pattern]
}

// RequestLogLevel 返回请求日志最低记录级别设置（debug|info|warning|error，默认 debug）。
func (s *Server) RequestLogLevel(r *http.Request) logging.Severity {
	level := logging.Severity(s.getSetting(r.Context(), store.SettingRequestLogLevel))
	switch level {
	case logging.SeverityDebug, logging.SeverityInfo, logging.SeverityWarning, logging.SeverityError:
		return level
	default:
		return logging.SeverityDebug
	}
}

func validateRPCJSON(limit int64, safeFields []string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			writeProtocolError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
		if err != nil {
			writeProtocolError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		if int64(len(data)) > limit {
			writeProtocolError(w, http.StatusRequestEntityTooLarge, "request body is too large")
			return
		}
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
			writeProtocolError(w, http.StatusBadRequest, "request body must be one JSON object")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		addSafeBodyAttributes(r, data, safeFields)
		next(w, r)
	}
}

func validateRPCQuery(allowed []string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for key, values := range r.URL.Query() {
			if !slices.Contains(allowed, key) {
				writeProtocolError(w, http.StatusBadRequest, "unknown query parameter: "+key)
				return
			}
			if len(values) != 1 {
				writeProtocolError(w, http.StatusBadRequest, "query parameter must not repeat: "+key)
				return
			}
		}
		next(w, r)
	}
}

func addSafeBodyAttributes(r *http.Request, data []byte, allowed []string) {
	if len(allowed) == 0 {
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return
	}
	for _, name := range allowed {
		raw, ok := fields[name]
		if !ok {
			continue
		}
		var scalar any
		if json.Unmarshal(raw, &scalar) != nil {
			continue
		}
		switch value := scalar.(type) {
		case string:
			logging.AddSafeAttribute(r.Context(), name, value)
		case float64, bool:
			logging.AddSafeAttribute(r.Context(), name, strings.TrimSpace(string(raw)))
		}
	}
}

type cachedRPCResponse struct {
	Code    string          `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (s *Server) requireIdempotency(route string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		if !validIdempotencyKey(key) {
			writeRPC(w, shared.CodeInvalidArgument, "valid Idempotency-Key is required", nil)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeProtocolError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		sum := sha256.Sum256(body)
		requestHash := hex.EncodeToString(sum[:])
		operator, _ := s.currentUser(r)

		// 幂等状态的清理与持久化不能依赖请求 context：客户端超时断开后 context
		// 被取消，预留会滞留成"只有预留、没有结果"的悬空记录，同键重试将永远
		// 拿到 outcome unknown。
		dbCtx := context.WithoutCancel(r.Context())

		s.idempotencyMu.Lock()
		defer s.idempotencyMu.Unlock()

		for {
			record, err := s.st.IdempotencyRecord(dbCtx, operator, route, key)
			switch {
			case err == nil:
				if record.ResponseJSON == "" {
					// 持锁期间同进程不可能存在在途请求：空响应记录必然是上次进程
					// 中断或结果未持久化遗留的悬空预留。接管它并按本次请求重新
					// 执行（即使请求体不同），而不是把调用方锁死在"结果未知"上。
					if err := s.st.DeleteIdempotencyReservation(dbCtx, operator, route, key, record.RequestHash); err != nil {
						writeRPC(w, shared.CodeInternalError, "failed to release stale idempotency reservation", nil)
						return
					}
					continue
				}
				if record.RequestHash != requestHash {
					writeRPC(w, shared.CodeConflict, "Idempotency-Key was already used with a different request", nil)
					return
				}
				var cached cachedRPCResponse
				if json.Unmarshal([]byte(record.ResponseJSON), &cached) != nil {
					writeRPC(w, shared.CodeInternalError, "stored idempotency result is invalid", nil)
					return
				}
				if replayWriter, ok := w.(interface{ SetIdempotencyReplayed(bool) }); ok {
					replayWriter.SetIdempotencyReplayed(true)
				}
				writeRPC(w, cached.Code, cached.Message, cached.Data)
				return
			case !errors.Is(err, store.ErrNotFound):
				writeRPC(w, shared.CodeInternalError, "failed to read idempotency state", nil)
				return
			}
			err = s.st.ReserveIdempotencyRecord(dbCtx, operator, route, key, requestHash)
			if err == nil {
				break
			}
			if !errors.Is(err, store.ErrIdempotencyReservationExists) {
				writeRPC(w, shared.CodeInternalError, "failed to reserve idempotency state", nil)
				return
			}
		}

		capture := newRPCCapture(w)
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					// handler panic：先释放预留再向外抛，交给外层恢复中间件记录。
					_ = s.st.DeleteIdempotencyReservation(dbCtx, operator, route, key, requestHash)
					panic(rec)
				}
			}()
			next(capture, r)
		}()

		if capture.status != http.StatusOK {
			_ = s.st.DeleteIdempotencyReservation(dbCtx, operator, route, key, requestHash)
			capture.flushTo(w)
			return
		}
		var response struct {
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		}
		if json.Unmarshal(capture.body.Bytes(), &response) != nil {
			writeRPC(w, shared.CodeInternalError, "failed to capture idempotency result", nil)
			return
		}
		cached := cachedRPCResponse{Code: response.Code, Message: response.Message, Data: response.Data}
		encoded, _ := json.Marshal(cached)
		if err := s.st.CompleteIdempotencyRecord(
			dbCtx, operator, route, key, requestHash, string(encoded),
		); err != nil {
			writeRPC(w, shared.CodeInternalError, "failed to persist idempotency result", nil)
			return
		}
		capture.flushTo(w)
		_ = s.st.DeleteExpiredIdempotencyRecords(dbCtx)
	}
}

func validIdempotencyKey(value string) bool {
	if len(value) < 8 || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || strings.ContainsRune("._:-", char) {
			continue
		}
		return false
	}
	return true
}

type rpcCapture struct {
	target http.ResponseWriter
	header http.Header
	body   bytes.Buffer
	status int
}

func newRPCCapture(target http.ResponseWriter) *rpcCapture {
	return &rpcCapture{target: target, header: make(http.Header)}
}

func (w *rpcCapture) Header() http.Header { return w.header }

func (w *rpcCapture) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *rpcCapture) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(data)
}

func (w *rpcCapture) SetRPCOutcome(code, message string) {
	if target, ok := w.target.(interface{ SetRPCOutcome(string, string) }); ok {
		target.SetRPCOutcome(code, message)
	}
}

func (w *rpcCapture) RPCIDs() (string, string) {
	if target, ok := w.target.(interface{ RPCIDs() (string, string) }); ok {
		return target.RPCIDs()
	}
	return "", ""
}

func (w *rpcCapture) ObserveID() string {
	if target, ok := w.target.(interface{ ObserveID() string }); ok {
		return target.ObserveID()
	}
	return ""
}

func (w *rpcCapture) flushTo(target http.ResponseWriter) {
	for key, values := range w.header {
		target.Header()[key] = append([]string(nil), values...)
	}
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	target.WriteHeader(status)
	_, _ = target.Write(w.body.Bytes())
}

// broadcastWriteSuccess 在写 RPC 成功（OK/ACCEPTED）返回时统一递增资源域版本并异步广播；
// 通过包装 ResponseWriter 观察 writeRPC 的 SetRPCOutcome，错误/业务失败不触发。
func (s *Server) broadcastWriteSuccess(topics []string, next http.HandlerFunc) http.HandlerFunc {
	copied := append([]string(nil), topics...)
	return func(w http.ResponseWriter, r *http.Request) {
		writer := &eventOutcomeWriter{
			ResponseWriter: w,
			onSuccess:      func() { s.publishResourceChange(copied...) },
		}
		next(writer, r)
	}
}

type eventOutcomeWriter struct {
	http.ResponseWriter
	onSuccess func()
	published bool
}

func (w *eventOutcomeWriter) SetRPCOutcome(code, safeMessage string) {
	if !w.published && (code == shared.CodeOK || code == shared.CodeAccepted) {
		w.published = true
		w.onSuccess()
	}
	if target, ok := w.ResponseWriter.(rpcResponseWriter); ok {
		target.SetRPCOutcome(code, safeMessage)
	}
}

func (w *eventOutcomeWriter) RPCIDs() (string, string) {
	if target, ok := w.ResponseWriter.(rpcResponseWriter); ok {
		return target.RPCIDs()
	}
	return "", ""
}

func (w *eventOutcomeWriter) ObserveID() string {
	if target, ok := w.ResponseWriter.(rpcResponseWriter); ok {
		return target.ObserveID()
	}
	return ""
}

func (w *eventOutcomeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// withETag 是高频只读列表的轻量 ETag 中间件：缓冲响应体，基于 RPC data 字段计算弱 ETag
// （忽略每次变化的 request_id/trace_id/observe_id），命中 If-None-Match 返回 304 空响应体。
// 它位于 gzip 中间件内侧：gzip 压缩时按既有约定保持弱 ETag，304 不会被压缩包装器改写。
func (s *Server) withETag(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			next(w, r)
			return
		}
		buffered := &etagResponseWriter{target: w}
		next(buffered, r)
		status := buffered.status
		if status == 0 {
			status = http.StatusOK
		}
		etag, ok := computeRPCDataETag(buffered.body.Bytes())
		if status != http.StatusOK || !ok {
			buffered.flush(status)
			return
		}
		header := w.Header()
		header.Set("ETag", etag)
		header.Set("Cache-Control", "private, no-cache")
		addVaryHeader(header, "Accept-Encoding")
		if etagMatches(r.Header.Values("If-None-Match"), etag) {
			header.Del("Content-Type")
			header.Del("Content-Length")
			w.WriteHeader(http.StatusNotModified)
			return
		}
		buffered.flush(status)
	}
}

type etagResponseWriter struct {
	target      http.ResponseWriter
	body        bytes.Buffer
	status      int
	wroteHeader bool
}

func (w *etagResponseWriter) Header() http.Header { return w.target.Header() }

func (w *etagResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.status = status
	w.wroteHeader = true
}

func (w *etagResponseWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.body.Write(data)
}

func (w *etagResponseWriter) flush(status int) {
	w.target.WriteHeader(status)
	if w.body.Len() > 0 && status != http.StatusNotModified && status != http.StatusNoContent {
		_, _ = w.target.Write(w.body.Bytes())
	}
}

func (w *etagResponseWriter) SetRPCOutcome(code, safeMessage string) {
	if target, ok := w.target.(rpcResponseWriter); ok {
		target.SetRPCOutcome(code, safeMessage)
	}
}

func (w *etagResponseWriter) SetIdempotencyReplayed(replayed bool) {
	if target, ok := w.target.(interface{ SetIdempotencyReplayed(bool) }); ok {
		target.SetIdempotencyReplayed(replayed)
	}
}

func (w *etagResponseWriter) RPCIDs() (string, string) {
	if target, ok := w.target.(rpcResponseWriter); ok {
		return target.RPCIDs()
	}
	return "", ""
}

func (w *etagResponseWriter) ObserveID() string {
	if target, ok := w.target.(rpcResponseWriter); ok {
		return target.ObserveID()
	}
	return ""
}

func (w *etagResponseWriter) Unwrap() http.ResponseWriter { return w.target }

// computeRPCDataETag 计算 RPC 响应 data 的弱 ETag；非成功信封/无效 JSON 不生成。
func computeRPCDataETag(body []byte) (string, bool) {
	if len(body) == 0 {
		return "", false
	}
	var envelope struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Code != shared.CodeOK {
		return "", false
	}
	hash := sha256.New()
	_, _ = hash.Write([]byte(envelope.Code))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(envelope.Message))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write(envelope.Data)
	sum := hash.Sum(nil)
	return `W/"` + hex.EncodeToString(sum[:16]) + `"`, true
}

func etagMatches(headerValues []string, etag string) bool {
	target := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for _, raw := range headerValues {
		for _, candidate := range strings.Split(raw, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				continue
			}
			if candidate == "*" {
				return true
			}
			candidate = strings.TrimPrefix(candidate, "W/")
			if candidate == target {
				return true
			}
		}
	}
	return false
}

func addVaryHeader(header http.Header, token string) {
	for _, value := range header.Values("Vary") {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	header.Add("Vary", token)
}
