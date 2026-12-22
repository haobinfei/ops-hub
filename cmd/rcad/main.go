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
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/core/rules"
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
	// 引擎选择：holmes（默认）| multi_agent。决定下面用哪个地址、调哪条协议。
	//
	// 两个地址分开而不是共用一个变量：HOLMES_URL 还被 model_gen.go 那条
	// 「模型建议生成」链路使用（它只认 Holmes 的 /api/chat），复用它会让
	// 「切多 Agent」把那条链路一起改坏——而它跟多 Agent 服务无关。
	engine := os.Getenv("RCA_ENGINE")
	if engine != rca.EngineMultiAgent {
		engine = rca.EngineHolmes
	}
	var serviceURL, token, model string
	if engine == rca.EngineMultiAgent {
		serviceURL = os.Getenv("AGENT_URL")
		token = os.Getenv("AGENT_SHARED_SECRET")
		// 多 Agent 服务的模型别名走 litellm 全名（如 deepseek/deepseek-chat），
		// 与 Holmes 的别名（deepseek）不是一套。留空则由服务端 DEFAULT_MODEL 决定，
		// 所以这里不套用 HOLMES_MODEL 的默认值——套了会传一个 litellm 解析不了的
		// 裸名过去，表现为每次调用都报 provider 未找到。
		model = env("AGENT_MODEL", "")
		if serviceURL == "" {
			logx.Fatal("RCA_ENGINE=multi_agent 但 AGENT_URL 未配置，rcad 没有可做的事")
		}
	} else {
		serviceURL = os.Getenv("HOLMES_URL")
		model = env("HOLMES_MODEL", "deepseek")
		if serviceURL == "" {
			logx.Fatal("HOLMES_URL 未配置，rcad 没有可做的事")
		}
	}

	// 影子引擎：正式引擎之外并行再调另一个引擎，结果只落 rca_shadow_finding
	// 供对照验证，不改变正式结论/自愈/通知。
	// 可取 holmes | multi_agent；与正式引擎相同 = 关闭（自己跟自己比没意义）。
	// 地址按影子引擎解析：holmes → HOLMES_URL/HOLMES_MODEL（影子没有 token）；
	// multi_agent → AGENT_URL/AGENT_MODEL/AGENT_SHARED_SECRET。
	shadowEngine := os.Getenv("RCA_SHADOW_ENGINE")
	if shadowEngine != rca.EngineHolmes && shadowEngine != rca.EngineMultiAgent {
		shadowEngine = ""
	}
	if shadowEngine == engine {
		if shadowEngine != "" {
			logx.Warnf("RCA_SHADOW_ENGINE=%s 与正式引擎相同，影子模式关闭", shadowEngine)
		}
		shadowEngine = ""
	}
	var shadowURL, shadowToken, shadowModel string
	switch shadowEngine {
	case rca.EngineMultiAgent:
		shadowURL = os.Getenv("AGENT_URL")
		shadowToken = os.Getenv("AGENT_SHARED_SECRET")
		shadowModel = env("AGENT_MODEL", "")
	case rca.EngineHolmes:
		shadowURL = os.Getenv("HOLMES_URL")
		shadowModel = env("HOLMES_MODEL", "deepseek")
	}
	if shadowEngine != "" && shadowURL == "" {
		logx.Warnf("RCA_SHADOW_ENGINE=%s 但对应服务地址未配置，影子模式关闭", shadowEngine)
		shadowEngine, shadowURL, shadowToken, shadowModel = "", "", "", ""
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
		URL:         serviceURL,
		Engine:      engine,
		AgentToken:  token,
		Model:       model,
		Timeout:     dur("RCA_TIMEOUT", 180*time.Second),
		MinSeverity: env("RCA_MIN_SEVERITY", "S2"),
		// 空 = 关闭对应能力（拓扑/preflight/症状反推各自降级，不报错）
		MetricsURL: env("VICTORIAMETRICS_URL", ""),
		LokiURL:    env("LOKI_URL", ""),
		// 影子引擎（空 = 关闭；只落 rca_shadow_finding，不影响正式结论）
		ShadowEngine: shadowEngine,
		ShadowURL:    shadowURL,
		ShadowModel:  shadowModel,
		ShadowToken:  shadowToken,
		Delay:        dur("RCA_DELAY", 90*time.Second),
		Rules:        rules.NewCatalog(rules.NewStore(pool, nil)),
		// 重跑配额（US-405）。留 0 用默认：去抖 90s、每 30 分钟最多 2 次。
		RerunDebounce:     dur("RCA_RERUN_DEBOUNCE", 0),
		RerunWindow:       dur("RCA_RERUN_WINDOW", 0),
		RerunMaxPerWindow: envInt("RCA_RERUN_MAX", 0),
	})
	svc.StartWorker(ctx, 5*time.Second)

	<-ctx.Done()
	logx.Info("收到退出信号，停止领取新任务，等待在跑调查收尾（≤200s）")
	done := make(chan struct{})
	go func() {
		svc.Wait()
		close(done)
	}()
	select {
	case <-done:
		logx.Info("在跑调查已全部结束，正常退出")
	case <-time.After(drainWait):
		logx.Warnf("等待在跑调查超时（%s），强制退出（未完成的调查由孤儿回收接管）", drainWait)
	}
}

// drainWait 优雅退出的等待上限：必须小于 Deployment 的
// terminationGracePeriodSeconds(240s)，留出进程退出余量。
// 单次调查上限 RCA_TIMEOUT(默认180s)+30s=210s，200s 覆盖绝大多数在跑调查。
const drainWait = 200 * time.Second

// waitForSchema 等 cored 把表建好。最多等 2 分钟，超时退出让 K8s 重启。
//
// 不能只检查一张表：曾经只查 rca_finding，结果 rcad 先于 cored 起来，
// 后面查 core_ticket_alerts 的新列（severity / labels）时列还不存在，
// 整轮自动入队静默失败。
//
// 同理，每次给 rca_finding 加列都要同步加到这里 —— 少查一列的后果是
// 那一轮查询报错后被 logx.Error 记下就返回，功能静默退化（#10 加的
// stale / anchor_up_seen 就在这个坑上）。
// rcaSchemaQuery 返回**没满足**的检查项名称（逗号分隔）；全部就绪时返回 NULL。
//
// 旧写法把所有条件 AND 成一个 bool，超时只能报一句「rca 表结构未就绪」，
// 看不出缺的是哪张表哪一列 —— 排查时还得把十几条条件逐条对库查一遍。
// 拆成 (名称, 是否满足) 的 VALUES 后，超时错误直接点名缺什么。
const rcaSchemaQuery = `
	SELECT string_agg(name, ', ' ORDER BY name)
	FROM (VALUES
		('表 rca_finding', to_regclass('rca_finding') IS NOT NULL),
		('表 rca_playbook', to_regclass('rca_playbook') IS NOT NULL),
		-- 0064 影子模式：影子调查要写这张表；缺了它每次调查都会白调一遍模型再落库失败
		('表 rca_shadow_finding', to_regclass('rca_shadow_finding') IS NOT NULL),
		-- 0065 断点续跑：运行期配置表与租约列；缺了领取/回收整轮报错
		('表 rca_runtime_config', to_regclass('rca_runtime_config') IS NOT NULL),
		('列 rca_finding.runner_id',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'runner_id')),
		('列 rca_finding.heartbeat_at',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'heartbeat_at')),
		('列 rca_finding.attempt',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'attempt')),
		('列 core_ticket_alerts.symptom_started_at',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'core_ticket_alerts'
			           AND column_name = 'symptom_started_at')),
		-- #10 RCA 重跑：stale / rerun_of / anchor_up_seen 缺一个，
		-- 重跑扫描整轮失败
		('列 rca_finding.stale',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'stale')),
		('列 rca_finding.rerun_of',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'rerun_of')),
		('列 rca_finding.anchor_up_seen',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'anchor_up_seen')),
		-- #10 复核豁免：review_skip_reason 缺了，扫描里那个
		-- review_skip_reason <> '' 的判定整轮报错
		('列 rca_finding.review_skip_reason',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'review_skip_reason')),
		-- 0058 多 Agent 引擎：engine / remediation 缺了，结果落库的
		-- UPDATE 会整条报错（列不存在）
		('列 rca_finding.engine',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'engine')),
		('列 rca_finding.remediation',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'remediation')),
		-- #9 锚点计数：重跑判定「锚点升级过没有」要读它
		('列 core_incidents.anchor_up_count',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'core_incidents'
			           AND column_name = 'anchor_up_count')),
		-- 0059 自愈执行生命周期：remediation_status 缺了，sweep 的
		-- 「扫非终态」查询整轮报错，自愈会永远停在 executing、没人知道
		('列 rca_finding.remediation_status',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'remediation_status')),
		-- 验收回执与失败原因：司命回调要写这几列
		('列 rca_finding.remediation_verify',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'remediation_verify')),
		('列 rca_finding.remediation_job_ids',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'remediation_job_ids')),
		('列 rca_finding.remediation_error',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'remediation_error')),
		('列 rca_finding.remediation_finished_at',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'remediation_finished_at')),
		-- 通知幂等标记：缺了它，终态通知只能靠内存记，重启后重复打扰人
		('列 rca_finding.remediation_notified_at',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'remediation_notified_at')),
		-- 事实包落库（司命验收的原故障背景）
		('列 rca_finding.original_ask',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'original_ask')),
		-- 实例级调查的覆盖面（0062）。缺了它 ListByIncident / triggerScoped /
		-- runDue 的查询整轮报错，实例级调查一条都跑不起来
		('列 rca_finding.incident_id',
			EXISTS (SELECT 1 FROM information_schema.columns
			         WHERE table_name = 'rca_finding'
			           AND column_name = 'incident_id'))
	) AS t(name, ok)
	WHERE NOT ok
`

func waitForSchema(ctx context.Context, pool *pgxpool.Pool) error {
	deadline := time.Now().Add(2 * time.Minute)
	var lastErr error
	for {
		var missing *string // 全部就绪时 string_agg 返回 NULL → Scan 得 nil
		err := pool.QueryRow(ctx, rcaSchemaQuery).Scan(&missing)
		if err == nil && missing == nil {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("rca 表结构未就绪（最后一次查询错误）: %w", lastErr)
			}
			reason := *missing
			if v, verr := maxAppliedMigration(ctx, pool); verr == nil {
				return fmt.Errorf("rca 表结构未就绪，缺少: %s（schema_migrations 最大版本 v%d —— cored 没起来或迁移没跑？）", reason, v)
			}
			return fmt.Errorf("rca 表结构未就绪，缺少: %s", reason)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// maxAppliedMigration 只用于超时错误里给个版本线索：schema_migrations 停在哪一版，
// 一眼能看出是「cored 根本没跑迁移」还是「迁移卡在某个版本」。查不到就忽略。
func maxAppliedMigration(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var v int
	err := pool.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v)
	return v, err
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
