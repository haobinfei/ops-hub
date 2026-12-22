package rca

// runtime_config.go —— 断点续跑的运行期配置（rca_runtime_config 单行表）。
//
// 为什么不是环境变量：孤儿阈值 / 重试上限 / 续跑窗口 / checkpoint TTL 都是
// 行为参数，SRE 需要在页面上随流量和额度调整，改环境变量 = 改 helm + 重启
// 两个进程。DB 为唯一真相源：cored 暴露读写接口，rcad 每个 tick 读（30s 缓存），
// rca-agent 的 TTL 清理直接读表。
//
// 默认值/区间与迁移 0065 的 DEFAULT / CHECK 约束逐字一致 —— 两处漂移的症状是
// 页面保存报 500（DB CHECK 拒绝）而纯函数校验说没问题。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

const (
	DefaultOrphanAfterSeconds  = 120
	DefaultMaxAttempts         = 3
	DefaultResumeWindowMinutes = 30
	DefaultCheckpointTTLHours  = 24

	MinOrphanAfterSeconds  = 30 // ≥ 3 × 心跳间隔(10s)
	MaxOrphanAfterSeconds  = 3600
	MinMaxAttempts         = 1
	MaxMaxAttempts         = 10
	MinResumeWindowMinutes = 1
	MaxResumeWindowMinutes = 1440
	MinCheckpointTTLHours  = 1
	MaxCheckpointTTLHours  = 720
)

// RuntimeConfig rca_runtime_config 的单行快照。
type RuntimeConfig struct {
	OrphanAfterSeconds  int        `json:"orphan_after_seconds"`
	MaxAttempts         int        `json:"max_attempts"`
	ResumeWindowMinutes int        `json:"resume_window_minutes"`
	CheckpointTTLHours  int        `json:"checkpoint_ttl_hours"`
	UpdatedBy           string     `json:"updated_by,omitempty"`
	UpdatedAt           *time.Time `json:"updated_at,omitempty"`
}

// DefaultRuntimeConfig 与迁移 0065 的 DEFAULT 值一致；读表失败时的安全回退。
func DefaultRuntimeConfig() RuntimeConfig {
	return RuntimeConfig{
		OrphanAfterSeconds:  DefaultOrphanAfterSeconds,
		MaxAttempts:         DefaultMaxAttempts,
		ResumeWindowMinutes: DefaultResumeWindowMinutes,
		CheckpointTTLHours:  DefaultCheckpointTTLHours,
	}
}

// Validate 区间校验。错误文案直接给页面展示，要能指导用户改哪个值。
func (c RuntimeConfig) Validate() error {
	switch {
	case c.OrphanAfterSeconds < MinOrphanAfterSeconds || c.OrphanAfterSeconds > MaxOrphanAfterSeconds:
		return fmt.Errorf("孤儿判定阈值需在 %d~%d 秒之间", MinOrphanAfterSeconds, MaxOrphanAfterSeconds)
	case c.MaxAttempts < MinMaxAttempts || c.MaxAttempts > MaxMaxAttempts:
		return fmt.Errorf("重试次数上限需在 %d~%d 之间", MinMaxAttempts, MaxMaxAttempts)
	case c.ResumeWindowMinutes < MinResumeWindowMinutes || c.ResumeWindowMinutes > MaxResumeWindowMinutes:
		return fmt.Errorf("续跑窗口需在 %d~%d 分钟之间", MinResumeWindowMinutes, MaxResumeWindowMinutes)
	case c.CheckpointTTLHours < MinCheckpointTTLHours || c.CheckpointTTLHours > MaxCheckpointTTLHours:
		return fmt.Errorf("checkpoint 保留时长需在 %d~%d 小时之间", MinCheckpointTTLHours, MaxCheckpointTTLHours)
	}
	return nil
}

// RuntimeConfig 读当前运行期配置。表/行不存在（迁移未跑完）时回退默认值，
// 不把调查主链路拖挂。
func (s *Service) RuntimeConfig(ctx context.Context) (RuntimeConfig, error) {
	cfg := DefaultRuntimeConfig()
	row := s.db.QueryRow(ctx, `
		SELECT orphan_after_seconds, max_attempts, resume_window_minutes,
		       checkpoint_ttl_hours, updated_by, updated_at
		FROM rca_runtime_config WHERE id = 1`)
	err := row.Scan(&cfg.OrphanAfterSeconds, &cfg.MaxAttempts, &cfg.ResumeWindowMinutes,
		&cfg.CheckpointTTLHours, &cfg.UpdatedBy, &cfg.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	return cfg, nil
}

// SaveRuntimeConfig 保存运行期配置（页面写接口调用）。先校验再写，写后刷新缓存。
func (s *Service) SaveRuntimeConfig(ctx context.Context, cfg RuntimeConfig, actor string) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO rca_runtime_config
		    (id, orphan_after_seconds, max_attempts, resume_window_minutes,
		     checkpoint_ttl_hours, updated_by, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, now())
		ON CONFLICT (id) DO UPDATE SET
		    orphan_after_seconds = EXCLUDED.orphan_after_seconds,
		    max_attempts = EXCLUDED.max_attempts,
		    resume_window_minutes = EXCLUDED.resume_window_minutes,
		    checkpoint_ttl_hours = EXCLUDED.checkpoint_ttl_hours,
		    updated_by = EXCLUDED.updated_by,
		    updated_at = now()`,
		cfg.OrphanAfterSeconds, cfg.MaxAttempts, cfg.ResumeWindowMinutes,
		cfg.CheckpointTTLHours, actor)
	if err != nil {
		return err
	}
	// 本进程内缓存立即失效（其它进程靠 30s 缓存自然过期）
	s.rtMu.Lock()
	s.rtAt = time.Time{}
	s.rtMu.Unlock()
	return nil
}

// cachedRuntimeConfig rcad 每个 tick 用的带缓存读取：30s 内不重复查表；
// 读失败/表缺失回退默认值并记日志，不阻塞调查。
func (s *Service) cachedRuntimeConfig(ctx context.Context) RuntimeConfig {
	s.rtMu.Lock()
	if !s.rtAt.IsZero() && time.Since(s.rtAt) < 30*time.Second {
		cfg := s.rtCache
		s.rtMu.Unlock()
		return cfg
	}
	s.rtMu.Unlock()

	cfg, err := s.RuntimeConfig(ctx)
	if err != nil {
		logx.Warnf("读取 rca_runtime_config 失败，使用默认值: %v", err)
		cfg = DefaultRuntimeConfig()
	}
	s.rtMu.Lock()
	s.rtCache = cfg
	s.rtAt = time.Now()
	s.rtMu.Unlock()
	return cfg
}
