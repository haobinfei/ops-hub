package core

// 通知去重的落库实现（core_notify_log）。
//
// 为什么必须落库：内存版重启就忘 —— 而通知循环会重启（发版、OOM、漂移），
// 重启后同一故障又发一遍，值班就会收到重复告警。去重是"不重复打扰"的唯一保证，
// 不能只活在进程里。

import (
	"context"

	"github.com/haobinfei/ops-hub/internal/core/notify"
)

type pgDedup struct{ s *Server }

// Seen 判断某个 (实例, 接收者, 渠道, 事件类型) 是否已发过。
func (d pgDedup) Seen(ctx context.Context, key string) (bool, error) {
	var exists bool
	err := d.s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM core_notify_log WHERE dedup_key = $1)`, key).Scan(&exists)
	return exists, err
}

// Mark 记录已发送。ON CONFLICT DO NOTHING：并发下两个 worker 同时发同一条时，
// 谁先写谁生效，另一个的 Seen 下一次查询就会命中。
func (d pgDedup) Mark(ctx context.Context, key string) error {
	_, err := d.s.db.Exec(ctx, `
		INSERT INTO core_notify_log (dedup_key) VALUES ($1)
		ON CONFLICT (dedup_key) DO NOTHING`, key)
	return err
}

var _ notify.Dedup = pgDedup{}
