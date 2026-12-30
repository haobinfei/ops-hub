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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/haobinfei/ops-hub/internal/core"
	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/db"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	logx.Setup("cored")
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("cored ")

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		logx.Fatal("DATABASE_URL 未设置")
	}
	authURL := env("AUTH_URL", "http://ops-hub-auth.ops-hub.svc")
	addr := env("ADDR", ":8080")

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

	if len(os.Args) > 1 && os.Args[1] == "import-tickets" {
		fs := flag.NewFlagSet("import-tickets", flag.ExitOnError)
		from := fs.String("from", os.Getenv("PORTAL_DSN"), "portal 库的 DSN")
		dry := fs.Bool("dry-run", false, "只读不写")
		var maps mapFlag
		fs.Var(&maps, "map", "portal 组名=core 组 id，可重复")
		_ = fs.Parse(os.Args[2:])
		if *from == "" {
			logx.Fatal("--from 或 PORTAL_DSN 必须给一个")
		}
		if err := importTickets(ctx, pool, importOptions{Source: *from, DryRun: *dry, GroupMap: maps.m}); err != nil {
			logx.Fatalf("迁移失败: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "seed" {
		reset := len(os.Args) > 2 && os.Args[2] == "--reset"
		if err := seed(ctx, pool, reset); err != nil {
			logx.Fatalf("写入示例数据失败: %v", err)
		}
		return
	}

	srv, err := core.New(core.Config{
		Addr: addr, AuthURL: authURL, ScanToken: os.Getenv("IAC_SCAN_TOKEN"),
		// 清单采集用（与 runner 共用同一个 OIDC 客户端，会话名不同以便审计区分）
		OIDCTokenURL:     os.Getenv("OIDC_TOKEN_URL"),
		OIDCClientID:     os.Getenv("OIDC_CLIENT_ID"),
		OIDCClientSecret: os.Getenv("OIDC_CLIENT_SECRET"),
		OIDCProviderARN:  os.Getenv("OIDC_PROVIDER_ARN"),
		GitToken:         os.Getenv("IAC_GIT_TOKEN"),
		// 告警层无团队：一线单值班面，告警不看 team 过滤（需配合依赖证据门）
		TeamlessAlerts: os.Getenv("ALERT_TEAMLESS") == "true",

		// 通知渠道：全部留空时只记日志（本地开发与灰度期不打扰人）
		FeishuOncallWebhook: os.Getenv("FEISHU_ONCALL_WEBHOOK"),
		FeishuDevWebhook:    os.Getenv("FEISHU_DEV_WEBHOOK"),
		FeishuSecret:        os.Getenv("FEISHU_SECRET"),
		SMTPHost:            os.Getenv("SMTP_HOST"),
		SMTPPort:            envInt("SMTP_PORT", 25),
		SMTPUser:            os.Getenv("SMTP_USER"),
		SMTPPass:            os.Getenv("SMTP_PASS"),
		SMTPFrom:            os.Getenv("SMTP_FROM"),
		SMTPStartTLS:        os.Getenv("SMTP_STARTTLS") == "true",
		NotifyLogOnly:       os.Getenv("NOTIFY_LOG_ONLY") == "true",
		NotifyBaseURL:       os.Getenv("OPS_HUB_BASE_URL"),
		// 发布域（ADR 0006）：仓库凭据加密主密钥（32 字节 base64，openssl rand -base64 32）
		ReleaseSecretKey:        os.Getenv("RELEASE_SECRET_KEY"),
		ReleaseSecretKeyVersion: envInt("RELEASE_SECRET_KEY_VERSION", 1),
		// 发布域：Argo CD 只读 token + 仅 sync 的写 token；committer 身份
		ArgoCDURL:               os.Getenv("ARGOCD_URL"),
		ArgoCDToken:             os.Getenv("ARGOCD_TOKEN"),
		ArgoCDSyncToken:         os.Getenv("ARGOCD_SYNC_TOKEN"),
		GitOpsCommitter:         os.Getenv("RELEASE_GITOPS_COMMITTER"),
		HelmRepoURL:             os.Getenv("RELEASE_HELM_REPO_URL"),
		ReleaseGitHubToken:      os.Getenv("RELEASE_GITHUB_TOKEN"),
		ReleaseRegistryToken:    os.Getenv("RELEASE_REGISTRY_TOKEN"),
		ReleaseRegistryUsername: os.Getenv("RELEASE_REGISTRY_USERNAME"),
		ReleaseRegistryPassword: os.Getenv("RELEASE_REGISTRY_PASSWORD"),
		ReleaseScanInterval:     envDuration("RELEASE_SCAN_INTERVAL", 5*time.Minute),
		ReleaseGitopsSSHKey:     os.Getenv("RELEASE_GITOPS_SSH_KEY"),
		ReleaseGitopsToken:      os.Getenv("RELEASE_GITOPS_TOKEN"),
	}, pool)
	if err != nil {
		logx.Fatalf("初始化 core 失败: %v", err)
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
		logx.Info("开始监听", "addr", addr, "authd", authURL)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logx.Fatalf("监听失败: %v", err)
		}
	}()

	<-ctx.Done()
	logx.Info("收到退出信号，开始优雅关闭")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logx.Error("优雅关闭超时", "err", err)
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
	as := authz.NewStore(pool)

	// 业务组与初始绑定是**幂等 upsert**，不受"审批表是否为空"影响。
	// 这一点很关键：装完如果没人有绑定，谁都进不了权限页，也就无法自救。
	// 1) 团队 + namespace 归属。团队是唯一身份（业务组概念已消掉）。
	// 团队只有两类：业务（serving）与基础设施（platform）。
	// 数据库/中间件（postgres/redis）归 platform —— 不该归业务管，
	// 有专职 DBA 时再拆 data 团队。运维平台自身不在这里（独立于 IT 平台之外）。
	// 团队负责人不写死在 seed 里，等有真人账号再挂 group_members(role='owner')。
	//
	// 资源作用域按 (cluster, namespace) 划分；seed 用 cluster='*'（通配所有集群），
	// 与存量迁移一致：默认对所有集群生效，需要按集群拆分时在团队页改成具体集群。
	scopes := func(ns ...string) []authz.TeamNamespace {
		out := make([]authz.TeamNamespace, 0, len(ns))
		for _, n := range ns {
			out = append(out, authz.TeamNamespace{Cluster: "*", Namespace: n})
		}
		return out
	}
	teams := []authz.Team{
		{Name: "platform", Description: "K8s/节点/数据库/中间件",
			Namespaces: scopes("argocd", "ops-hub", "monitoring", "logging", "tracing",
				"istio-ingress", "cert-manager", "postgres", "redis")},
		{Name: "serving", Description: "serving 主/绿两侧",
			Namespaces: scopes("serving", "serving-next")},
	}
	for _, t := range teams {
		if err := as.EnsureTeam(ctx, t); err != nil {
			return err
		}
		for _, ns := range t.Namespaces {
			if err := as.AttachNamespace(ctx, t.Name, ns.Cluster, ns.Namespace); err != nil {
				return err
			}
		}
	}
	logx.Info("团队已写入", "count", len(teams))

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
		logx.Info("管理员已绑定全局 sre", "email", adminEmail)
	} else {
		logx.Warn("没找到管理员账号，跳过初始绑定", "err", err)
	}

	return nil
}

// envInt 读整型环境变量，非法或未设时用默认值。
func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}
