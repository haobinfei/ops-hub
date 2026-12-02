// cored 是运维中枢的业务服务（core）。
//
// 子命令：
//
//	cored          启动 HTTP 服务
//	cored seed     往审批表塞几条示例单（仅在表为空时执行）
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/haobinfei/ops-hub/internal/core"
	"github.com/haobinfei/ops-hub/internal/core/approval"
	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/db"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("cored ")

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL 未设置")
	}
	authURL := env("AUTH_URL", "http://ops-hub-auth.ops-hub.svc")
	addr := env("ADDR", ":8080")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, dsn)
	if err != nil {
		log.Fatalf("数据库不可用: %v", err)
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		log.Fatalf("迁移失败: %v", err)
	}

	if len(os.Args) > 1 && os.Args[1] == "import-tickets" {
		fs := flag.NewFlagSet("import-tickets", flag.ExitOnError)
		from := fs.String("from", os.Getenv("PORTAL_DSN"), "portal 库的 DSN")
		dry := fs.Bool("dry-run", false, "只读不写")
		var maps mapFlag
		fs.Var(&maps, "map", "portal 组名=core 组 id，可重复")
		_ = fs.Parse(os.Args[2:])
		if *from == "" {
			log.Fatal("--from 或 PORTAL_DSN 必须给一个")
		}
		if err := importTickets(ctx, pool, importOptions{Source: *from, DryRun: *dry, GroupMap: maps.m}); err != nil {
			log.Fatalf("迁移失败: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "seed" {
		reset := len(os.Args) > 2 && os.Args[2] == "--reset"
		if err := seed(ctx, pool, reset); err != nil {
			log.Fatalf("写入示例数据失败: %v", err)
		}
		return
	}

	srv, err := core.New(core.Config{Addr: addr, AuthURL: authURL}, pool)
	if err != nil {
		log.Fatalf("初始化 core 失败: %v", err)
	}
	// 后台任务：作业租约回收（agent 失联/任务卡住的兜底）
	srv.Start(ctx)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("监听 %s，authd=%s", addr, authURL)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("监听失败: %v", err)
		}
	}()

	<-ctx.Done()
	log.Print("收到退出信号，开始优雅关闭")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Printf("优雅关闭超时: %v", err)
	}
}

// mapFlag 支持重复的 --map a=b
type mapFlag struct{ m map[string]string }

func (f *mapFlag) String() string { return "" }
func (f *mapFlag) Set(v string) error {
	if f.m == nil {
		f.m = map[string]string{}
	}
	parts := strings.SplitN(v, "=", 2)
	if len(parts) != 2 {
		return fmt.Errorf("格式应为 from=to: %s", v)
	}
	f.m[parts[0]] = parts[1]
	return nil
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// seed 只在空表时写入，避免重复执行把示例数据堆成几十条。
// reset 为 true 时先清空审批表再写入示例（仅用于演示环境重建数据）。
// 业务组与绑定不受影响 —— 它们是幂等 upsert。
func seed(ctx context.Context, pool *pgxpool.Pool, reset bool) error {
	store := approval.NewStore(pool)
	as := authz.NewStore(pool)

	// 业务组与初始绑定是**幂等 upsert**，不受"审批表是否为空"影响。
	// 这一点很关键：装完如果没人有绑定，谁都进不了权限页，也就无法自救。
	// 1) 团队 + namespace 归属。团队是唯一身份（业务组概念已消掉）。
	// 团队只有两类：业务（serving）与基础设施（platform）。
	// 数据库/中间件（postgres/redis）归 platform —— 不该归业务管，
	// 有专职 DBA 时再拆 data 团队。运维平台自身不在这里（独立于 IT 平台之外）。
	// 团队负责人不写死在 seed 里，等有真人账号再挂 group_members(role='owner')。
	teams := []authz.Team{
		{Name: "platform", Description: "K8s/节点/数据库/中间件",
			Namespaces: []string{"argocd", "ops-hub", "monitoring", "logging", "tracing",
				"istio-ingress", "cert-manager", "postgres", "redis"}},
		{Name: "serving", Description: "serving 主/绿两侧",
			Namespaces: []string{"serving", "serving-next"}},
	}
	for _, t := range teams {
		if err := as.CreateTeam(ctx, t); err != nil {
			return err
		}
		for _, ns := range t.Namespaces {
			if err := as.AttachNamespace(ctx, t.Name, ns); err != nil {
				return err
			}
		}
	}
	log.Printf("已写入 %d 个团队", len(teams))

	// 2) 初始管理员绑到全局 sre，否则装好之后谁都批不了
	var adminID, adminEmail string
	err := pool.QueryRow(ctx, `SELECT id::text, email FROM users WHERE platform_role = 'admin' ORDER BY created_at LIMIT 1`).
		Scan(&adminID, &adminEmail)
	if err == nil {
		if _, err := as.AddBinding(ctx, authz.Binding{
			SubjectType: "user", SubjectID: adminID, Role: "sre",
			ScopeType: "global", ScopeID: "", GrantedBy: "seed",
		}); err != nil {
			return err
		}
		log.Printf("已把 %s 绑到全局 sre", adminEmail)
	} else {
		log.Printf("没找到管理员账号，跳过初始绑定: %v", err)
	}

	if reset {
		if _, err := pool.Exec(ctx, `TRUNCATE core_approvals`); err != nil {
			return err
		}
		log.Print("--reset：已清空审批表")
	}

	n, err := store.Count(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		log.Printf("审批表已有 %d 条示例单，跳过写入", n)
		return nil
	}

	samples := []*approval.Approval{
		{Domain: "作业", Title: "调整副本数 · serving-next", Requester: "李维", Risk: "high",
			Cap: "job:approve", Namespace: "serving-next", SLAMinutes: 30,
			Reason: "压测要跑 500 并发，绿侧先加一个副本。",
			Impact: "绿侧 2 → 3 副本，连接池 3 × 101 = 303，超过 PG 的 max_connections(200)",
			Params: []approval.Param{{K: "目标", V: "serving-next", Def: "serving"}, {K: "副本数", V: "3", Def: "2"}}},
		{Domain: "效能", Title: "v1.9.0 home-edge · 升主侧", Requester: "王锐", Risk: "mid",
			Cap: "release:approve", Namespace: "serving", SLAMinutes: 60,
			Reason: "绿侧观察 40 分钟，5xx 0.02%，p99 210ms，判据全过。",
			Impact: "主侧 100% 流量切到 v1.9.0，旧版本保留 30 分钟可回滚",
			Params: []approval.Param{{K: "版本", V: "v1.9.0", Def: "v1.8.7"}, {K: "目标", V: "serving", Def: "serving-next"}}},
		{Domain: "作业", Title: "清理已完成 Job · fault-demo", Requester: "定时任务", Risk: "low",
			Cap: "job:approve", Namespace: "fault-demo", SLAMinutes: 60,
			Reason: "每日清理，保留最近 3 个。",
			Impact: "删除 fault-demo 下 12 个 Completed 状态的 Job，不影响运行中的",
			Params: []approval.Param{{K: "命名空间", V: "fault-demo", Def: "（空）"}, {K: "保留", V: "3", Def: "3"}}},
	}
	for _, a := range samples {
		if _, err := store.Create(ctx, a); err != nil {
			return err
		}
	}
	log.Printf("已写入 %d 条示例审批单", len(samples))
	return nil
}
