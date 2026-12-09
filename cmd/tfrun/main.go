// tfrun 是基础设施域的执行器：抢 run、跑 terraform、回写结果。
//
// 它与 cored 分开部署的理由不是「微服务化」，而是权限：
//   - 它必须能访问云 API 与对象存储（因而不该和对外提供 HTTP 的 cored 同生共死）；
//   - 它不需要、也不该有 k8s API 权限（Deployment 里 automountSAT=false 与 RBAC 都不给）；
//   - 它跑的是别人的代码（terraform 模块），必须能单独限流、单独重启、单独扩缩。
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/haobinfei/ops-hub/internal/iac"
	"github.com/haobinfei/ops-hub/internal/iac/artifact"
	"github.com/haobinfei/ops-hub/internal/iac/exec"
	"github.com/haobinfei/ops-hub/internal/platform/db"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	logx.Setup("tfrun")
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("tfrun ")

	// 同一个镜像有两种用法：常驻 runner，或作为 CronJob 触发一轮漂移扫描。
	// 不引入第二个镜像，是因为多一个镜像就多一份要同步的漏洞面。
	scanDrift := flag.Bool("scan-drift", false, "触发一轮漂移检测后退出（供 CronJob 调用）")
	flag.Parse()
	if *scanDrift {
		if err := triggerDriftScan(); err != nil {
			logx.Fatalf("触发漂移扫描失败: %v", err)
		}
		return
	}

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		logx.Fatal("DATABASE_URL 未设置")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// tfrun 不跑迁移：schema 由 cored 启动时统一管。
	// 两个进程同时迁移会在早期版本上撞锁，排查起来毫无线索。
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		logx.Fatalf("数据库不可用: %v", err)
	}
	defer closePool(pool)

	arts, err := artifact.Open(artifact.Config{
		Dir:       env("ARTIFACT_DIR", "/var/lib/ops-hub/tf"),
		Endpoint:  os.Getenv("ARTIFACT_S3_ENDPOINT"),
		Bucket:    os.Getenv("ARTIFACT_S3_BUCKET"),
		AccessKey: os.Getenv("ARTIFACT_S3_ACCESS_KEY"),
		SecretKey: os.Getenv("ARTIFACT_S3_SECRET_KEY"),
		UseSSL:    os.Getenv("ARTIFACT_S3_USE_SSL") == "true",
		Region:    os.Getenv("ARTIFACT_S3_REGION"),
	})
	if err != nil {
		logx.Fatalf("日志存储不可用: %v", err)
	}

	bucket := os.Getenv("TF_BACKEND_BUCKET")
	if bucket == "" {
		logx.Fatal("TF_BACKEND_BUCKET 未设置：没有 state 后端，apply 会写到容器本地盘并随 Pod 消失")
	}

	workRoot := env("TF_WORK_DIR", "/tmp/opshub-tf")
	if err := os.MkdirAll(workRoot, 0o750); err != nil {
		logx.Fatalf("创建工作目录失败: %v", err)
	}

	// provider 缓存目录要自己建：它挂在 emptyDir 上，会把镜像里的目录盖成空的。
	// 不存在时 terraform 只是警告并关掉缓存 —— 于是每次 run 都重新下载 provider，
	// 而"只是慢一点"的故障不会有人报，只会让每次 plan 多花一两分钟。
	if dir := os.Getenv("TF_PLUGIN_CACHE_DIR"); dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			logx.Fatalf("创建 provider 缓存目录失败: %v", err)
		}
	}

	r := exec.New(exec.Config{
		Terraform: env("TF_BIN", "terraform"),
		WorkRoot:  workRoot,
		GitToken:  os.Getenv("GIT_TOKEN"),
		// deploy token 的用户名不是 oauth2；不配时按 PAT 的约定走
		GitUser: env("GIT_USER", "oauth2"),

		// 自建 OIDC 联邦：本集群不是 ACK，没有 RRSA 的 token 文件，
		// 改用平台自己的 authd 换 token（client_credentials）。
		OIDCTokenURL:     os.Getenv("OIDC_TOKEN_URL"),
		OIDCClientID:     os.Getenv("OIDC_CLIENT_ID"),
		OIDCClientSecret: os.Getenv("OIDC_CLIENT_SECRET"),
		OIDCProviderARN:  os.Getenv("OIDC_PROVIDER_ARN"),
		Artifacts:        arts,
		Store:            iac.NewStore(pool),
		PlanTimeout:      dur("PLAN_TIMEOUT", 20*time.Minute),
		ApplyTimeout:     dur("APPLY_TIMEOUT", 60*time.Minute),
		ClaimInterval:    dur("CLAIM_INTERVAL", 3*time.Second),
		QueueTimeout:     dur("QUEUE_TIMEOUT", 30*time.Minute),

		BackendBucket:    bucket,
		BackendEndpoint:  os.Getenv("TF_BACKEND_ENDPOINT"),
		BackendRegion:    env("TF_BACKEND_REGION", "us-east-1"),
		BackendAccessKey: os.Getenv("TF_BACKEND_ACCESS_KEY"),
		BackendSecretKey: os.Getenv("TF_BACKEND_SECRET_KEY"),
	})

	logx.Info("启动", "terraform", env("TF_BIN", "terraform"), "workdir", workRoot)
	if err := r.Loop(ctx); err != nil && ctx.Err() == nil {
		logx.Fatalf("执行循环退出: %v", err)
	}
	logx.Info("已停止")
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
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(n) * time.Second
	}
	return def
}

func closePool(pool *pgxpool.Pool) { pool.Close() }

// triggerDriftScan 调 cored 的扫描接口。只入队，不会 apply ——
// 检测出来的计划挂在列表里等人点应用。
func triggerDriftScan() error {
	// 注意端口：core 的 Service 暴露的是 80（targetPort 才是 8080），
	// 写 :8080 会得到一个「dial tcp ... i/o timeout」，看起来像网络策略问题。
	base := env("SCAN_URL", "http://ops-hub-core.ops-hub.svc")
	token := os.Getenv("SCAN_TOKEN")
	if token == "" {
		return errors.New("SCAN_TOKEN 未设置（应由 Secret 注入）")
	}
	body := []byte(`{}`)
	req, err := http.NewRequest(http.MethodPost, base+"/api/v1/iac/drift/scan", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	logx.Warn("扫描接口非 200", "status", resp.StatusCode, "body", strings.TrimSpace(string(raw)))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("非 200：%d", resp.StatusCode)
	}
	return nil
}
