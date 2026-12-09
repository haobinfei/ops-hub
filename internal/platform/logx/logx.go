// Package logx 是全平台统一的日志入口。
//
// 之前所有服务都用标准库 log.Printf：没有级别、没有字段、时间戳还要靠 k8s 补，
// 一条错误和一条「已加载 3 条规则」长得一模一样，出问题时只能 grep 字符串。
//
// 这里用标准库 log/slog（Go 1.21+，不引第三方依赖），做到三件事：
//
//  1. 级别：debug / info / warn / error，可按 LOG_LEVEL 过滤
//  2. 结构：text（人读）/ json（采集），默认 text
//  3. 上下文：请求级字段（request_id / user / ticket）随 ctx 传递
//
// 迁移策略：新代码用 Ctx(ctx).Info/Warn/Error 带字段；老代码的 log.Printf
// 通过 Bridge 也走同一个 handler（级别统一记 info），避免一次性改 190 处出错。
package logx

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"strings"
)

// Config 是日志配置，来自环境变量。
type Config struct {
	Service string // 写进每条的 service 字段，多服务混采时靠它区分
	Level   string // debug | info | warn | error
	Format  string // text | json
}

// FromEnv 读取 LOG_LEVEL / LOG_FORMAT。默认 info + json：
// 平台统一按 JSON 采集（filebeat/Loki 直接解析字段）；本地调试可设
// LOG_FORMAT=text 换成人读格式。
func FromEnv(service string) Config {
	return Config{
		Service: service,
		Level:   envOr("LOG_LEVEL", "info"),
		Format:  envOr("LOG_FORMAT", "json"),
	}
}

// Setup 初始化全局 logger。每个 cmd 的 main 第一行调用。
//
// 同时把标准库 log 桥接到同一个 handler —— 这样尚未迁移的 log.Printf
// 也会带上时间、级别、service，而不是游离在 slog 之外。
func Setup(service string) *slog.Logger {
	return SetupWith(FromEnv(service))
}

func SetupWith(cfg Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: parseLevel(cfg.Level)}
	var h slog.Handler
	if strings.EqualFold(cfg.Format, "json") {
		h = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		h = slog.NewTextHandler(os.Stderr, opts)
	}
	h = h.WithAttrs([]slog.Attr{slog.String("service", cfg.Service)})

	l := slog.New(h)
	slog.SetDefault(l)
	Bridge(h)
	return l
}

// Bridge 让标准库 log 的输出也走 slog handler（固定 info 级别）。
//
// go vet 不会提醒 log.Printf 没级别，所以只能靠桥接兜住存量代码，
// 再按文件逐步迁移。SetFlags(0) 是为了不出现「2026/12/09 10:00:00」式的双时间戳。
func Bridge(h slog.Handler) {
	log.SetFlags(0)
	log.SetOutput(slog.NewLogLogger(h, slog.LevelInfo).Writer())
}

type ctxKey struct{}

// With 往 ctx 里挂日志字段（request_id、user、ticket_id 等）。
//
//	d.Ctx(ctx).Error("建单失败", "err", err, "fingerprint", fp)
func With(ctx context.Context, args ...any) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	prev, _ := ctx.Value(ctxKey{}).([]slog.Attr)
	return context.WithValue(ctx, ctxKey{}, append(prev, attrsOf(args)...))
}

// CtxLogger 是带 ctx 字段的 logger，额外提供 printf 风格方法 ——
// 存量代码大量是 logx.Errorf("%s: %v", x, err) 这种写法，
// 直接返回 *slog.Logger 会编译不过（slog 没有 Errorf）。
type CtxLogger struct {
	*slog.Logger
}

// Infof / Warnf / Errorf 是 printf 透传，等价于把格式化结果当 msg。
// 新代码请用 Info/Warn/Error + 字段。
func (l *CtxLogger) Infof(format string, args ...any)  { l.Logger.Info(fmt.Sprintf(format, args...)) }
func (l *CtxLogger) Warnf(format string, args ...any)  { l.Logger.Warn(fmt.Sprintf(format, args...)) }
func (l *CtxLogger) Errorf(format string, args ...any) { l.Logger.Error(fmt.Sprintf(format, args...)) }

// Ctx 取出 ctx 上的字段，返回带这些字段的 logger。
// ctx 为空时返回默认 logger，调用方不需要判空。
func Ctx(ctx context.Context) *CtxLogger {
	l := slog.Default()
	if ctx != nil {
		if as, ok := ctx.Value(ctxKey{}).([]slog.Attr); ok && len(as) > 0 {
			l = l.With(toAny(as)...)
		}
	}
	return &CtxLogger{l}
}

func attrsOf(args []any) []slog.Attr {
	out := make([]slog.Attr, 0, len(args)/2+1)
	for i := 0; i < len(args); i += 2 {
		key := fmt.Sprint(args[i])
		if i+1 >= len(args) {
			out = append(out, slog.String(key, "(缺少值)"))
			break
		}
		out = append(out, slog.Any(key, args[i+1]))
	}
	return out
}

func toAny(as []slog.Attr) []any {
	out := make([]any, 0, len(as)*2)
	for _, a := range as {
		out = append(out, a.Key, a.Value.Any())
	}
	return out
}

// 包级便捷方法：没有 ctx 的场景（启动、退出、定时任务）直接用。
// 有 ctx 时优先 Ctx(ctx)，才能带上 request_id 之类的字段。
func Info(msg string, args ...any)  { slog.Info(msg, args...) }
func Warn(msg string, args ...any)  { slog.Warn(msg, args...) }
func Error(msg string, args ...any) { slog.Error(msg, args...) }
func Debug(msg string, args ...any) { slog.Debug(msg, args...) }

// Printf 风格的便捷方法：只为迁就存量代码（格式串里带 %s/%d 的场合）。
// 新代码请用 Info/Warn/Error + 字段，别把变量拼进 msg。
func Infof(format string, args ...any)  { slog.Info(fmt.Sprintf(format, args...)) }
func Warnf(format string, args ...any)  { slog.Warn(fmt.Sprintf(format, args...)) }
func Errorf(format string, args ...any) { slog.Error(fmt.Sprintf(format, args...)) }

// Err 是错误字段的统一写法：slog.Any("err", err) 在 text 下会打成 err=...，
// 在 json 下 nest 成对象（含 message）；统一 key 名方便检索。
func Err(err error) slog.Attr {
	if err == nil {
		return slog.String("err", "")
	}
	return slog.Any("err", err)
}

// Fatal 记一条 error 然后退出。slog 本身没有 Fatal，
// 这里固定用 os.Exit(1)：启动期失败就该让容器重启，不该带着半残状态运行。
func Fatal(msg string, args ...any) {
	slog.Error(msg, args...)
	os.Exit(1)
}

// Fatalf 是 Fatal 的 printf 形式，只为迁就存量代码的写法 ——
// 新代码请用 Fatal("建单失败", "err", err)，别再拼字符串。
func Fatalf(format string, args ...any) {
	slog.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}
