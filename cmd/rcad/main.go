// rcad 是根因分析执行器（与 cored 分开部署）。
//
// 为什么拆：RCA 是长任务（几十秒到几分钟）、吃内存（拼 prompt 几十到
// 几百 KB）、依赖多个外部服务（Holmes / VictoriaMetrics / Loki）。放在
// cored 里会占住 API 的协程——任何一个外部依赖变慢，工单接口就跟着卡；
// 而且 cored 每次发版重启都会打断正在跑的调查。
//
// 分工：
//
//	cored  手动触发只插一行 pending，读结果、采纳都是短动作
//	rcad   自动入队 → 反推症状起点 → 到点领取 → 调 Holmes → 写结果
//
// 两者通过 PG 通信，不引入消息队列。
//
// 注意：rcad 不跑数据库迁移（避免和 cored 并发迁移冲突），启动时等表就绪。
// rcad 挂了，自动调查会堆在 pending——监控上应该对「pending 堆积 > 10min」
// 告警，否则表现只是「AI 分析怎么不出了」。
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/core/faulttree"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/db"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
	"github.com/haobinfei/ops-hub/internal/rca"
)

func main() {
	logx.Setup("rcad")
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[rcad] ")

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		logx.Fatal("DATABASE_URL 未设置")
	}
	holmesURL := os.Getenv("HOLMES_URL")
	if holmesURL == "" {
		logx.Fatal("HOLMES_URL 未配置，rcad 没有可做的事")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, dsn)
	if err != nil {
		logx.Fatalf("数据库不可用: %v", err)
	}
	defer pool.Close()

	// 等 cored 把迁移跑完。rcad 自己不做迁移：两个进程同时改 schema 会撞
	// schema_migrations 的主键，谁先谁后都不确定。
	if err := waitForSchema(ctx, pool); err != nil {
		logx.Fatalf("等待表结构就绪超时: %v", err)
	}

	svc := rca.New(pool, ticket.NewStore(pool), rca.Config{
		URL:         holmesURL,
		Model:       env("HOLMES_MODEL", "deepseek"),
		Timeout:     dur("RCA_TIMEOUT", 180*time.Second),
		MinSeverity: env("RCA_MIN_SEVERITY", "S2"),
		// 空 = 关闭对应能力（拓扑/preflight/症状反推各自降级，不报错）
		MetricsURL: env("VICTORIAMETRICS_URL", ""),
		LokiURL:    env("LOKI_URL", ""),
		RulesDir:   env("ALERT_RULES_DIR", "/etc/alerts"),
		Delay:      dur("RCA_DELAY", 90*time.Second),
		FaultTree:  faulttree.NewResolver(pool),
		// 重跑配额（US-405）。留 0 用默认：去抖 90s、每 30 分钟最多 2 次。
		RerunDebounce:     dur("RCA_RERUN_DEBOUNCE", 0),
		RerunWindow:       dur("RCA_RERUN_WINDOW", 0),
		RerunMaxPerWindow: envInt("RCA_RERUN_MAX", 0),
	})
	svc.StartWorker(ctx, 5*time.Second)

	<-ctx.Done()
	logx.Info("收到退出信号，停止领取新任务")
}

// waitForSchema 等 cored 把表建好。最多等 2 分钟，超时退出让 K8s 重启。
//
// 不能只检查一张表：曾经只查 rca_finding，结果 rcad 先于 cored 起来，
// 后面查 core_ticket_alerts 的新列（severity / labels）时列还不存在，
// 整轮自动入队静默失败。
//
// 同理，每次给 rca_finding 加列都要同步加到这里 —— 少查一列的后果是
// 那一轮查询报错后被 logx.Error 记下就返回，功能静默退化（#10 加的
// stale / anchor_up_seen 就在这个坑上）。
func waitForSchema(ctx context.Context, pool *pgxpool.Pool) error {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		var ok bool
		err := pool.QueryRow(ctx, `
			SELECT to_regclass('rca_finding') IS NOT NULL
			   AND to_regclass('rca_playbook') IS NOT NULL
			   AND EXISTS (SELECT 1 FROM information_schema.columns
			               WHERE table_name = 'core_ticket_alerts'
			                 AND column_name = 'symptom_started_at')
			   -- #10 RCA 重跑：stale / rerun_of / anchor_up_seen 缺一个，
			   -- 重跑扫描整轮失败
			   AND EXISTS (SELECT 1 FROM information_schema.columns
			               WHERE table_name = 'rca_finding'
			                 AND column_name = 'stale')
			   AND EXISTS (SELECT 1 FROM information_schema.columns
			               WHERE table_name = 'rca_finding'
			                 AND column_name = 'rerun_of')
			   AND EXISTS (SELECT 1 FROM information_schema.columns
			               WHERE table_name = 'rca_finding'
			                 AND column_name = 'anchor_up_seen')
			   -- #10 复核豁免：review_skip_reason 缺了，扫描里那个
			   -- review_skip_reason <> '' 的判定整轮报错，
			   -- 表现为「锚点升级后再也不标待复核、也不记录豁免」
			   AND EXISTS (SELECT 1 FROM information_schema.columns
			               WHERE table_name = 'rca_finding'
			                 AND column_name = 'review_skip_reason')
			   -- #9 锚点计数：重跑判定「锚点升级过没有」要读它
			   AND EXISTS (SELECT 1 FROM information_schema.columns
			               WHERE table_name = 'core_incidents'
			                 AND column_name = 'anchor_up_count')`).Scan(&ok)
		if err == nil && ok {
			return nil
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = errors.New("rca 表结构未就绪")
			}
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func dur(k string, def time.Duration) time.Duration {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		logx.Warn("环境变量不是合法时长，用默认值", "key", k, "value", v, "default", def)
		return def
	}
	return d
}

// envInt 读整数环境变量。0 与负数是"没配"的意思 —— 调用方据此用默认值，
// 所以这里把非法值也归零而不是报错（配置写错不该让 rcad 起不来）。
func envInt(k string, def int) int {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		logx.Warn("环境变量不是合法正整数，用默认值", "key", k, "value", v, "default", def)
		return def
	}
	return n
}
