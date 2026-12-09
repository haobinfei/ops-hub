# 日志规范（2026-12-09）

## 一句话

统一入口 `internal/platform/logx`（标准库 `log/slog`，不引第三方）。**输出默认 JSON**，字段可直接被 Loki / filebeat 解析。

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `LOG_FORMAT` | `json` | `json`（默认，采集用）/ `text`（本地人读） |

五个服务（`alertd` / `cored` / `authd` / `rcad` / `tfrun`）在 `main` 第一行调用 `logx.Setup("<service>")`，
每条日志自带 `service` 字段 —— 多服务混采时靠它区分，不必依赖文件名。

## 输出长什么样

```json
{"time":"2026-12-09T10:43:13+08:00","level":"ERROR","msg":"DATABASE_URL 未设置","service":"cored"}
{"time":"...","level":"INFO","msg":"规则已加载","count":42,"service":"alertd"}
{"time":"...","level":"WARN","msg":"对账失败（不影响评估）","phase":"启动","err":"...","service":"alertd"}
```

## 怎么写

```go
// 有 ctx：带上请求级字段（request_id / user / ticket_id）
logx.Ctx(ctx).Error("建单失败", "err", err, "fingerprint", fp)

// 无 ctx：启动、退出、定时任务
logx.Info("开始监听", "addr", addr, "issuer", issuer)
logx.Warn("环境变量不是合法时长，用默认值", "key", k, "value", v)
logx.Error("优雅关闭超时", "err", err)

// 启动期致命：记一条再退出（不要用 panic）
logx.Fatal("数据库不可用", "err", err)
```

规则：

1. **`msg` 是给人读的短句，变量一律进字段**，不要 `fmt.Sprintf` 拼进 msg —— 拼进去就没法按字段过滤/聚合
2. 错误统一用 `"err", err`（`logx.Err(err)` 同义），别用 `error` / `e` / `原因` 混着写
3. 级别口径：`Info` = 正常状态变化；`Warn` = 能继续但要有人知道；`Error` = 这次操作失败；`Fatal` = 进程起不来
4. 不要在循环里逐条打 Info（会把日志打爆），聚合后打一条带 `count`

## 存量代码：已全部迁移（2026-12-09）

`internal/` 下 169 处 `log.Printf` 已清零：错误路径统一 `logx.Error(..., "err", err)`，
可继续的异常 `logx.Warnf`，状态变化 `logx.Infof`。`logx.Bridge` 仍然保留 ——
第三方库若用标准库 `log`，输出依旧走同一个 handler，不会出现两种格式混采。

新代码**不允许**再出现 `log.Print*`（`grep -rn "log\.Print" --include=*.go internal` 应为 0）。

## 请求级日志（cored）

`cored` 的入口统一包了一层中间件（`internal/core/middleware.go`）：

- 每个请求生成 `request_id`（优先沿用上游 `X-Request-ID`），写进 ctx 并回填响应头
- 请求结束打一条 access log：`status` / `ms` / `bytes`
- 级别：5xx→Error、4xx→Warn、2xx/3xx→**Debug**（`/healthz` 完全不打，否则 k8s 探针会把日志打爆）

下游要带上 request_id，就用 `logx.Ctx(r.Context())`：

```go
logx.Ctx(r.Context()).Error("查询告警失败", "err", err)
logx.Ctx(r.Context()).Errorf("建单失败 ticket=%s: %v", code, err) // 存量写法也能用
```

**已接线**：所有带 `r *http.Request` 的 handler 里的 69 处日志都改成了 `logx.Ctx(r.Context())`，
请求内的每条日志都带同一个 `request_id`（有测试钉住）。`logx.Ctx` 返回的 `*CtxLogger`
额外提供 `Infof/Warnf/Errorf`，所以存量的 printf 写法不用改参数就能带上下文。

**尚未接线**：定时任务、goroutine 里没有 `r`，这些仍然用包级 `logx.Info/Error`（没有 request_id，正常）。

## 还没做

- 请求级日志：`cored` 的 HTTP 中间件还没往 ctx 里塞 `request_id`（`logx.With` 已就绪，接线即可）
- 日志采样 / 限流：高频错误（比如数据库掉线时每秒一条）没有抑制
- 与审计（`core_audit`）的分工：审计是**业务事实**（谁改了什么，进库可查），日志是**运行观测**（可丢）。两者不要互相替代
