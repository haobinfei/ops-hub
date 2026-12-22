// alertd 是告警评估引擎：PromQL/LogQL 规则周期求值，命中后落成 core 的工单。
//
// 从 portal 迁入。与原版的差别只有一个：Sink 写 core 的工单表，不再写 portal。
// 引擎本体（internal/alertengine）原样搬过来，没改判定逻辑。
//
// 多副本：StatefulSet，按 hostname 末尾序号 hash 分片；
// for 状态在 Redis（key 只由 rule+fingerprint 决定），扩缩容不会重置计时。
//
// 环境变量：
//
//	DATABASE_URL         core 库
//	VICTORIAMETRICS_URL   含 /select/N/prometheus 前缀
//	LOKI_URL              可选，没有 loki 规则时不必给
//	REDIS_ADDR            默认 redis-master.redis.svc:6379
//	ALERT_INTERVAL        默认 30s
//	ALERT_RELOAD_INTERVAL 轮询规则 active_version 的周期，默认 30s
//	SHARD_TOTAL           副本数，默认 1（不分片）
//	DRY_RUN=1             只打日志不建单
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/haobinfei/ops-hub/internal/alertengine"
	"github.com/haobinfei/ops-hub/internal/core/rules"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/db"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

func main() {
	logx.Setup("alertd")
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("alertd ")

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		logx.Fatal("DATABASE_URL 未设置")
	}
	vmURL := os.Getenv("VICTORIAMETRICS_URL")
	if vmURL == "" {
		logx.Fatal("VICTORIAMETRICS_URL 未设置")
	}
	interval := envDur("ALERT_INTERVAL", 30*time.Second)
	total := envInt("SHARD_TOTAL", 1)
	dryRun := os.Getenv("DRY_RUN") == "1"

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, dsn)
	if err != nil {
		logx.Fatalf("数据库不可用: %v", err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		logx.Fatalf("迁移失败: %v", err)
	}

	ruleStore := rules.NewStore(pool, nil)
	ruleCatalog := rules.NewCatalog(ruleStore)
	// 读取库里的生效版本（DB 是唯一真相源；不再挂载规则目录）。
	loadActive := func() (int, []alertengine.Rule, error) {
		v, err := ruleStore.ActiveVersion(ctx)
		if err != nil {
			return 0, nil, err
		}
		if v == 0 {
			return 0, nil, nil
		}
		snap, err := ruleStore.LoadRelease(ctx, v)
		if err != nil {
			return v, nil, err
		}
		rr, ee := snap.EngineRules()
		if err := alertengine.ValidateRules(rr, ee); err != nil {
			return v, nil, err
		}
		return v, rr, nil
	}
	activeVersion, ruleList, err := loadActive()
	if err != nil {
		logx.Fatalf("加载生效规则失败: %v", err)
	}
	if activeVersion == 0 {
		logx.Warn("尚无生效规则版本（active_version=0），等待规则发布")
	}
	logx.Info("规则已加载", "count", len(ruleList), "version", activeVersion)
	// 指纹不稳定的规则每次重建都会新建工单，必须在启动时就拦住
	for _, w := range alertengine.CheckFingerprintStability(ruleList) {
		logx.Warn("规则配置警告", "detail", w)
	}

	rdb := redis.NewClient(&redis.Options{
		Addr:     env("REDIS_ADDR", "redis-master.redis.svc:6379"),
		Password: os.Getenv("REDIS_PASSWORD"),
		DB:       envInt("REDIS_DB", 1),
	})
	if err := rdb.Ping(ctx).Err(); err != nil {
		logx.Fatalf("连接 Redis 失败（for 状态存这里）: %v", err)
	}
	defer func() { _ = rdb.Close() }()

	var sink alertengine.Sink
	if dryRun {
		sink = &alertengine.LogSink{DryRun: true}
		logx.Warn("DRY_RUN 模式：只打日志，不建单")
	} else {
		cs := alertengine.NewCoreSink(ticket.NewStore(pool).
			WithRules(ruleCatalog).
			// 默认关闭：跨团队找证据宿主会把业务告警并进 infra 单。
			WithCrossTeamEvidence(os.Getenv("EVIDENCE_CROSS_TEAM") == "true").
			WithSilences(ticket.NewSilenceResolver(pool)))
		// catalog 身份富化：数据来自 KSM 导出的 platform.io/* 标签
		cs.Apps = alertengine.NewAppEnricher(alertengine.NewVMClient(vmURL), os.Getenv("ALERT_CLUSTER"))
		sink = cs
	}

	var lokiCli *alertengine.LokiClient
	if lu := os.Getenv("LOKI_URL"); lu != "" {
		lokiCli = alertengine.NewLokiClient(lu)
	}

	mc := alertengine.NewMetrics()
	mc.SetActiveVersion(activeVersion)
	eng := &alertengine.Engine{
		VM:       alertengine.NewVMClient(vmURL),
		Loki:     lokiCli,
		State:    alertengine.NewStateStore(rdb),
		Sink:     sink,
		Shard:    alertengine.Shard{Index: shardIndex(os.Getenv("HOSTNAME"), total), Total: total},
		Interval: interval,
		Metrics:  mc,
	}
	eng.Reload(ruleList)
	logx.Info("开始评估", "shard", eng.Shard.Index, "shards", total, "interval", interval)

	// 启动对账：先让页面和状态对齐，再开始产生新状态。
	reconcile := func(when string) {
		st, err := alertengine.Reconcile(ctx, pool, eng.State, eng.Sink, eng.Shard)
		if err != nil {
			logx.Warn("对账失败（不影响评估）", "phase", when, "err", err)
			return
		}
		if st.Fixed() > 0 {
			logx.Info("对账完成", "phase", when,
				"reconciled_ghosts", st.Resolved, "reevaluated_missed", st.Reset)
		}
	}
	reconcile("启动")

	go eng.Run(ctx)

	// 定时对账：运行期间两边也会漂（Redis 淘汰、写库失败、规则改名）。
	// 默认 5 分钟；RECONCILE_INTERVAL 可覆盖，设 0 关闭。
	go func() {
		iv := 5 * time.Minute
		if v := os.Getenv("RECONCILE_INTERVAL"); v != "" {
			if d, err := time.ParseDuration(v); err == nil {
				iv = d
			}
		}
		if iv <= 0 {
			return
		}
		t := time.NewTicker(iv)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				reconcile("定时")
			}
		}
	}()

	// 生效传播：每 30 秒查一次 active_version，变了才拉快照校验后重载；
	// 校验/读取失败保留上一份有效规则并打点，绝不半加载。
	go func() {
		reloadEvery := envDur("ALERT_RELOAD_INTERVAL", 30*time.Second)
		if reloadEvery <= 0 {
			reloadEvery = 30 * time.Second
		}
		t := time.NewTicker(reloadEvery)
		defer t.Stop()
		cur := activeVersion
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				v, err := ruleStore.ActiveVersion(ctx)
				if err != nil {
					logx.Error("检查规则生效版本失败，保留上一份有效配置", "err", err)
					continue
				}
				if v == cur {
					continue
				}
				snap, err := ruleStore.LoadRelease(ctx, v)
				if err != nil {
					logx.Error("规则重载失败，保留上一份有效配置", "version", v, "err", err)
					continue
				}
				rr, ee := snap.EngineRules()
				if err := alertengine.ValidateRules(rr, ee); err != nil {
					logx.Error("规则重载校验失败，保留上一份有效配置", "version", v, "err", err)
					continue
				}
				eng.Reload(rr)
				mc.SetActiveVersion(v)
				cur = v
				logx.Info("规则已重载", "version", v, "count", len(rr))
			}
		}
	}()

	mux := http.NewServeMux()
	mux.Handle("/metrics", mc.Handler())
	mux.Handle("/healthz", mc.HealthHandler(interval))
	srv := &http.Server{Addr: env("ADDR", ":9090"), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logx.Error("健康检查端口退出", "err", err)
		}
	}()

	<-ctx.Done()
	logx.Info("开始优雅退出")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

// shardIndex 用 hostname 末尾的序号做分片键：
// StatefulSet 的 pod 名是固定的（alertd-0/1/2），重启不会换片。
func shardIndex(host string, total int) int {
	if total <= 1 {
		return 0
	}
	i := strings.LastIndex(host, "-")
	if i < 0 || i == len(host)-1 {
		return 0
	}
	n, err := strconv.Atoi(host[i+1:])
	if err != nil {
		return 0
	}
	return n % total
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
