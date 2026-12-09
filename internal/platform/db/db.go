// Package db 负责连接池与迁移。
//
// 迁移是「启动时自动执行、按版本号递增、单事务」的最小实现：
// 没上线之前改 schema 直接改 0001，上线之后必须追加新文件。
package db

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

//go:embed migrations/*.sql
var migrations embed.FS

func Open(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("解析 DATABASE_URL: %w", err)
	}
	cfg.MaxConns = 10
	cfg.MaxConnIdleTime = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("连接数据库: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping 数据库: %w", err)
	}
	return pool, nil
}

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return nil, err
	}
	out := make([]migration, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		idx := strings.Index(e.Name(), "_")
		if idx <= 0 {
			return nil, fmt.Errorf("迁移文件名需形如 0001_init.sql: %s", e.Name())
		}
		v, err := strconv.Atoi(e.Name()[:idx])
		if err != nil {
			return nil, fmt.Errorf("迁移版本号非法: %s", e.Name())
		}
		b, err := migrations.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: v, name: e.Name(), sql: string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	if err := checkDuplicateVersions(out); err != nil {
		return nil, err
	}
	return out, nil
}

// checkDuplicateVersions 拦住版本号重复。
//
// 为什么必须有这道检查：schema_migrations.version 是主键，两个文件同号时
// 有两种失败方式，都很糟 ——
//   - 若该版本已应用过：后一个被静默跳过，表根本不会建（最难查的错）
//   - 若都没应用：第二个 INSERT 撞主键，迁移中途失败，进程起不来
//
// 两种情况都不该等到启动之后才发现。这里在加载阶段直接报出是哪两个文件。
func checkDuplicateVersions(list []migration) error {
	seen := make(map[int]string, len(list))
	for _, m := range list {
		if prev, ok := seen[m.version]; ok {
			return fmt.Errorf("迁移版本号重复: %04d 同时出现在 %s 和 %s —— 改号时别忘了同步改文件名前缀",
				m.version, prev, m.name)
		}
		seen[m.version] = m.name
	}
	return nil
}

// Migrate 逐个应用未执行的迁移。失败即返回，不吞错误。
//
// 用 advisory lock 串行化：authd 和 cored 可能同时启动，两个进程都跑迁移
// 会撞上 CREATE TABLE 的竞态。锁号是任意固定值，只要全平台一致即可。
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(918273645)`); err != nil {
		return fmt.Errorf("获取迁移锁: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock(918273645)`)
	}()
	return migrateLocked(ctx, pool)
}

func migrateLocked(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version int PRIMARY KEY,
		name    text NOT NULL,
		applied timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("创建 schema_migrations: %w", err)
	}

	applied := map[int]bool{}
	rows, err := pool.Query(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	list, err := loadMigrations()
	if err != nil {
		return err
	}
	for _, m := range list {
		if applied[m.version] {
			continue
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, m.sql); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("应用迁移 %s: %w", m.name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`, m.version, m.name); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		logx.Infof("已应用迁移 %s", m.name)
	}
	return nil
}
