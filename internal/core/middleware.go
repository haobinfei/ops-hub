package core

// 请求级日志（PRD 05 之外的运行观测基建）。
//
// 一次请求里往往会打出好几条日志（鉴权、查库、写审计），没有 request_id 就只能
// 按时间猜哪些是同一次。这里做两件事：
//
//	1. 给每个请求生成 request_id（优先用上游 X-Request-ID），放进 ctx，
//	   下游用 logx.Ctx(ctx) 打的每条日志都自动带它
//	2. 请求结束时打一条 access log：status / 耗时 / 路由
//
// 级别约定：5xx → Error，4xx → Warn，2xx/3xx → Debug。
// 之所以不是全 Info：/healthz 每几秒一次，全 Info 会把日志打爆，
// 而正常请求本来也不需要出现在默认级别里。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

// withRequestLog 是 cored 唯一的 HTTP 中间件。
func withRequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 健康检查不记 access log：k8s 每 10 秒一次，正常时毫无信息量
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}

		id := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if id == "" {
			id = newRequestID()
		}
		ctx := logx.With(r.Context(),
			"request_id", id,
			"method", r.Method,
			"path", r.URL.Path,
		)
		ctx = context.WithValue(ctx, reqIDKey{}, id)
		w.Header().Set("X-Request-ID", id)

		sw := &statusWriter{ResponseWriter: w}
		start := time.Now()
		next.ServeHTTP(sw, r.WithContext(ctx))

		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		l := logx.Ctx(ctx)
		attrs := []any{"status", sw.status, "ms", time.Since(start).Milliseconds(), "bytes", sw.bytes}
		switch {
		case sw.status >= 500:
			l.Error("请求失败", attrs...)
		case sw.status >= 400:
			l.Warn("请求被拒", attrs...)
		default:
			l.Debug("请求完成", attrs...)
		}
	})
}

// RequestID 返回本次请求的 request_id（已由中间件注入）。
// handler 把它放进错误响应里，用户报"页面打不开"时就能直接对上日志 ——
// 否则只能靠时间戳猜，而时间戳在高频接口上根本没有区分度。
func RequestID(ctx context.Context) string {
	if v, ok := ctx.Value(reqIDKey{}).(string); ok {
		return v
	}
	return ""
}

type reqIDKey struct{}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 随机源不可用时退化成时间戳：宁可不唯一，也不能因为日志挂了请求
		return "req-" + time.Now().Format("20060102150405.000000")
	}
	return hex.EncodeToString(b[:])
}
