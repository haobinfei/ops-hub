// authd 是运维中枢的认证服务。
//
// 一个进程只做一件事：证明「你是谁」。业务授权不在这里。
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/haobinfei/ops-hub/internal/auth"
	"github.com/haobinfei/ops-hub/internal/platform/config"
	"github.com/haobinfei/ops-hub/internal/platform/db"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

func main() {
	logx.Setup("authd")
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("authd ")

	cfg, err := config.Load()
	if err != nil {
		logx.Fatalf("配置错误: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		logx.Fatalf("数据库不可用: %v", err)
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		logx.Fatalf("迁移失败: %v", err)
	}

	svc, err := auth.New(cfg, pool)
	if err != nil {
		logx.Fatalf("初始化认证服务: %v", err)
	}
	if err := svc.Bootstrap(ctx); err != nil {
		logx.Fatalf("初始化管理员失败: %v", err)
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           svc.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		logx.Info("开始监听", "addr", cfg.Addr, "issuer", cfg.Issuer)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logx.Fatalf("监听失败: %v", err)
		}
	}()

	<-ctx.Done()
	logx.Info("收到退出信号，开始优雅关闭")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logx.Error("优雅关闭超时", "err", err)
		os.Exit(1)
	}
	logx.Info("已退出")
}
