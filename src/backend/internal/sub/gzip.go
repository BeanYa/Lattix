package sub

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
)

const (
	// gzipMinSize 是启用压缩的响应体大小阈值：小响应压缩收益不及 CPU/头部开销。
	gzipMinSize = 2048
)

// WithGzipResponse 在需要时把响应写入包装为按阈值压缩的 ResponseWriter，返回
// 写入器与收尾函数（必须在 handler 返回前排空/关闭 gzip 流）。不满足条件
// （不支持 gzip、WebSocket Upgrade、已压缩/二进制大流）时零开销透传。
func WithGzipResponse(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, func()) {
	if r == nil || r.Method == http.MethodHead || !requestAcceptsGzip(r) || isUpgradeRequest(r) {
		return w, func() {}
	}
	gw := &GzipResponseWriter{underlying: w, request: r}
	return gw, gw.Close
}

// GzipMiddleware 为 HTTP handler 链提供轻量 gzip 压缩（仅 JSON/文本、>2KB、
// 支持 Accept-Encoding: gzip；跳过 WebSocket Upgrade 与已压缩/二进制响应）。
func GzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrapped, finish := WithGzipResponse(w, r)
		defer finish()
		next.ServeHTTP(wrapped, r)
	})
}

func requestAcceptsGzip(r *http.Request) bool {
	header := r.Header.Get("Accept-Encoding")
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, params, _ := strings.Cut(part, ";")
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "gzip" && name != "*" {
			continue
		}
		qualityZero := false
		for _, param := range strings.Split(params, ";") {
			key, value, found := strings.Cut(param, "=")
			if !found {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(key), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || q <= 0 {
					qualityZero = true
				}
			}
		}
		if qualityZero {
			continue
		}
		if name == "gzip" {
			return true
		}
	}
	return false
}

func isUpgradeRequest(r *http.Request) bool {
	if r.Header.Get("Upgrade") != "" {
		return true
	}
	for _, value := range r.Header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func compressibleContentType(contentType string) bool {
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if mediaType == "" {
		return false
	}
	if mediaType == "application/json" || mediaType == "application/problem+json" ||
		mediaType == "application/javascript" || mediaType == "application/xml" ||
		mediaType == "application/x-yaml" || mediaType == "image/svg+xml" {
		return true
	}
	return strings.HasPrefix(mediaType, "text/")
}

// GzipResponseWriter 缓冲到阈值后决定是否压缩，超过阈值立即转为流式写出，
// 并转发日志/幂等中间件依赖的可选 ResponseWriter 接口。
type GzipResponseWriter struct {
	underlying  http.ResponseWriter
	request     *http.Request
	status      int
	wroteHeader bool
	decided     bool
	compress    bool
	buf         bytes.Buffer
	gz          *gzip.Writer
}

func (g *GzipResponseWriter) Header() http.Header { return g.underlying.Header() }

func (g *GzipResponseWriter) WriteHeader(status int) {
	if g.wroteHeader {
		return
	}
	g.status = status
	g.wroteHeader = true
	if status == http.StatusSwitchingProtocols || status == http.StatusNoContent || status == http.StatusNotModified {
		g.decide()
	}
}

func (g *GzipResponseWriter) Write(data []byte) (int, error) {
	if !g.wroteHeader {
		g.status = http.StatusOK
		g.wroteHeader = true
	}
	if !g.decided {
		_, _ = g.buf.Write(data)
		if g.buf.Len() > gzipMinSize {
			g.decide()
		}
		return len(data), nil
	}
	if g.compress {
		return g.gz.Write(data)
	}
	return g.underlying.Write(data)
}

func (g *GzipResponseWriter) decide() {
	if g.decided {
		return
	}
	g.decided = true
	status := g.status
	if status == 0 {
		status = http.StatusOK
	}
	header := g.Header()
	contentType := header.Get("Content-Type")
	if contentType == "" && g.buf.Len() > 0 {
		contentType = http.DetectContentType(g.buf.Bytes())
		header.Set("Content-Type", contentType)
	}
	eligible := status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified &&
		status != http.StatusSwitchingProtocols &&
		header.Get("Content-Encoding") == "" && header.Get("Content-Range") == "" &&
		compressibleContentType(contentType)
	g.compress = eligible && g.buf.Len() > gzipMinSize
	if g.compress {
		header.Set("Content-Encoding", "gzip")
		addVaryAcceptEncoding(header)
		header.Del("Content-Length")
		// 压缩后的字节表示与未压缩表示不同，强 ETag 必须降级为弱 ETag。
		if etag := header.Get("ETag"); etag != "" {
			header.Set("ETag", weakenETag(etag))
		}
	}
	g.underlying.WriteHeader(status)
	if g.buf.Len() > 0 {
		if g.compress {
			g.gz = gzip.NewWriter(g.underlying)
			_, _ = g.gz.Write(g.buf.Bytes())
		} else {
			_, _ = g.underlying.Write(g.buf.Bytes())
		}
		g.buf.Reset()
	}
}

func addVaryAcceptEncoding(header http.Header) {
	for _, value := range header.Values("Vary") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "Accept-Encoding") {
				return
			}
		}
	}
	header.Add("Vary", "Accept-Encoding")
}

// Flush 实现 http.Flusher：未决定时先按未压缩透传写出缓冲，随后透传底层 Flush。
func (g *GzipResponseWriter) Flush() {
	if !g.decided {
		if g.status == 0 {
			g.status = http.StatusOK
		}
		g.decided = true
		g.compress = false
		g.underlying.WriteHeader(g.status)
		if g.buf.Len() > 0 {
			_, _ = g.underlying.Write(g.buf.Bytes())
			g.buf.Reset()
		}
	} else if g.compress && g.gz != nil {
		_ = g.gz.Flush()
	}
	if flusher, ok := g.underlying.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Close 结束响应：未决定时按缓冲大小决定是否压缩，并关闭 gzip 流写出 footer。
func (g *GzipResponseWriter) Close() {
	if !g.decided {
		g.decide()
	}
	if g.gz != nil {
		_ = g.gz.Close()
		g.gz = nil
	}
}

func (g *GzipResponseWriter) Unwrap() http.ResponseWriter { return g.underlying }

func (g *GzipResponseWriter) SetRPCOutcome(code, message string) {
	if target, ok := g.underlying.(interface{ SetRPCOutcome(string, string) }); ok {
		target.SetRPCOutcome(code, message)
	}
}

func (g *GzipResponseWriter) SetIdempotencyReplayed(replayed bool) {
	if target, ok := g.underlying.(interface{ SetIdempotencyReplayed(bool) }); ok {
		target.SetIdempotencyReplayed(replayed)
	}
}

func (g *GzipResponseWriter) RPCIDs() (string, string) {
	if target, ok := g.underlying.(interface{ RPCIDs() (string, string) }); ok {
		return target.RPCIDs()
	}
	return "", ""
}

func (g *GzipResponseWriter) ObserveID() string {
	if target, ok := g.underlying.(interface{ ObserveID() string }); ok {
		return target.ObserveID()
	}
	return ""
}

// weakenETag 把强 ETag 转为弱 ETag（幂等）。
func weakenETag(etag string) string {
	if etag == "" || strings.HasPrefix(etag, "W/") {
		return etag
	}
	return "W/" + etag
}
