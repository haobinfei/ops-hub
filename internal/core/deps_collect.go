package core

// 应用依赖采集（PRD 05 §#2 依赖证据门）。
//
// 解决的问题：系统原本不知道"这个服务用了这个 DB"。合并只能靠人在故障树上
// 画因果边，画错了会把无关故障并成一张（两个不相干业务同时报警 → 误并）。
//
// 数据来源（按可靠性排序）：
//
//  1. pg_stat_activity —— 最强。application_name 是**此刻真实在连**的客户端。
//     它能验证静态标签没有撒谎（标签说服务这个 app、实际 0 连接），
//     也能发现遗留连接与灰度期的临时连接。
//  2. exporter 静态标签 served_app —— 中。配置一漂移就错。
//  3. 人工登记 —— 最弱，仅兜底（表里 source='manual'）。
//
// last_seen 是这套机制的核心：只有"近 10 分钟内真实连过"的 app 才算有效依赖。
// 采集写库、合并侧只读（见 doc 里的证据门）。

import (
	"context"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// depFreshWindow 依赖的有效期。合并判定只认这个窗口内出现过的依赖：
// 三天前连过一次不算"现在在用"。
const depFreshWindow = 10 * time.Minute

// appDependency 是一条采集结果。
type appDependency struct {
	AppID   string
	DepKind string
	DepID   string
	Conns   float64
	Source  string
}

// startDepCollect 定期采集依赖关系。
func (s *Server) startDepCollect(ctx context.Context) {
	if !s.vm.ok() {
		// 没有指标后端就采集不了。不报错 —— 依赖表是"锦上添花"，
		// 缺了它合并照样按维度与因果边工作，只是少了共享资源的证据。
		logx.Ctx(ctx).Info("未配置 VictoriaMetrics，跳过依赖采集")
		return
	}
	go func() {
		// 与合并时间窗（2h）相比，5 分钟足够新鲜；太频繁只是白打指标库
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.collectDependencies(ctx)
		}
	}()
}

func (s *Server) collectDependencies(ctx context.Context) {
	deps, errs := s.fetchDependencies(ctx)
	if len(errs) > 0 {
		for _, e := range errs {
			logx.Ctx(ctx).Warn("依赖采集部分失败", "err", e)
		}
	}
	if len(deps) == 0 {
		return
	}
	if err := s.upsertDependencies(ctx, deps); err != nil {
		logx.Ctx(ctx).Error("写入依赖关系失败", "err", err, "count", len(deps))
		return
	}
	logx.Ctx(ctx).Info("依赖关系已更新", "count", len(deps))
}

// fetchDependencies 从指标后端取"谁在连哪个中间件"。
//
// 用 application_name 而不是静态标签：它是客户端真实上报的连接名，
// 一个 DB 服务 N 个 app 就是 N 条序列，天然支持一对多，
// 也不会因为 app 增减而让静态标签失效。
func (s *Server) fetchDependencies(ctx context.Context) ([]appDependency, []string) {
	var errs []string

	out := make([]appDependency, 0, 32)
	// dep_id 的取值必须与告警侧 depOf 同口径（ADR 0002 决定二）：
	// middleware_id 优先（稳定逻辑 id），缺失时退到 instance（exporter 抓取地址）。
	// 两边不同值会让证据门 Either「Known=true 但没人连 → 直接挡掉」或
	// 「Known=false → 降级放行」，两种都不对。
	depID := func(m map[string]string) string {
		if v := strings.TrimSpace(m["middleware_id"]); v != "" {
			return v
		}
		return strings.TrimSpace(m["instance"])
	}

	// PG：按 instance + application_name 聚合连接数。
	// 查询里必须带上 middleware_id（可能没有——_ 用 by 拆不了，改用全标签再取），
	// 所以按 instance/application_name/middleware_id 三列聚合（多了不影响行数，
	// 同一 instance 的 middleware_id 恒定）。
	if samples, err := s.vm.query(ctx,
		`sum by (instance, middleware_id, application_name) (pg_stat_activity_count)`); err == nil {
		for _, x := range samples {
			app := normalizeAppName(x.Metric["application_name"])
			id := depID(x.Metric)
			if app == "" || id == "" || x.Value <= 0 {
				continue
			}
			out = append(out, appDependency{
				AppID: app, DepKind: "postgresql", DepID: id,
				Conns: x.Value, Source: "pg_stat_activity",
			})
		}
	} else {
		errs = append(errs, "查询 pg_stat_activity_count 失败: "+err.Error())
	}

	// Redis 没有 application_name（不是连接级元数据），退一步用 exporter 的
	// served_app 静态标签 —— 可靠性差一档，所以 source 如实标注。
	if samples, err := s.vm.query(ctx,
		`sum by (instance, middleware_id, served_app) (redis_connected_clients)`); err == nil {
		for _, x := range samples {
			app := normalizeAppName(x.Metric["served_app"])
			id := depID(x.Metric)
			if app == "" || id == "" {
				continue
			}
			out = append(out, appDependency{
				AppID: app, DepKind: "redis", DepID: id,
				Conns: x.Value, Source: "exporter_label",
			})
		}
	}
	return out, errs
}

// normalizeAppName 把连接名规整成 app_id。
//
// 现实里 application_name 有几种写法：直接是 app_id、带前缀（k8s 里的
// "app-7f8c9d-x2k4"）、JDBC 会拼上参数（"app?ApplicationName=..."）。
// 这里做保守的规整：只取主标识，认不出来的原样返回 —— 宁可留一个匹配不上的
// 依赖，也不要把两个不同的 app 归成一个（那会直接导致误并）。
func normalizeAppName(raw string) string {
	s := raw
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if s == "" || s == "-" || s == "unknown" {
		return ""
	}
	// <deployment>-<replicaset hash>-<pod random> → <deployment>
	//
	// 只认这套完整的 k8s 形态（hash 8~10 位 + random 4~6 位字母数字）。
	// 不认"只带一层后缀"的情况：剥多了就等于把两个不同的 app 归成一个，
	// 那会直接导致误并；剥少了最多是"这条依赖匹配不上"，安全得多。
	if parts := strings.Split(s, "-"); len(parts) >= 3 {
		last, prev := parts[len(parts)-1], parts[len(parts)-2]
		if looksLikeHash(prev) && isShortAlnum(last) {
			return strings.Join(parts[:len(parts)-2], "-")
		}
	}
	return s
}

// isShortAlnum：k8s 给 Pod 生成的随机后缀，5 位左右的小写字母数字。
func isShortAlnum(s string) bool {
	if len(s) < 4 || len(s) > 6 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// looksLikeHash 判断一段是不是 k8s 生成的 ReplicaSet 后缀（小写字母数字、长度 6~10）。
//
// 真实取值：deployment-7f8c9d-x2k4 里的 7f8c9d 是 6 位，
// 也有 9~10 位的写法（随集群版本变化），所以范围放宽到 6~10。
func looksLikeHash(s string) bool {
	if len(s) < 6 || len(s) > 10 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// upsertDependencies 写库。同一 (app, kind, id) 累加连接数、刷新 last_seen。
func (s *Server) upsertDependencies(ctx context.Context, deps []appDependency) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, d := range deps {
		if _, err := tx.Exec(ctx, `
			INSERT INTO core_app_dependencies (app_id, dep_kind, dep_id, source, conns, last_seen)
			VALUES ($1, $2, $3, $4, $5, now())
			ON CONFLICT (app_id, dep_kind, dep_id) DO UPDATE
			SET conns = EXCLUDED.conns,
			    source = EXCLUDED.source,
			    last_seen = now()`,
			d.AppID, d.DepKind, d.DepID, d.Source, d.Conns); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// DepsOf 返回某个中间件实例当前的服务方（合并侧用的证据门）。
//
// 只返回 depFreshWindow 内真实连过的 app —— 这就是"证据"二字的含义：
// 标签说依赖没用，得看到连接。
func (s *Server) depsOf(ctx context.Context, kind, depID string) ([]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT app_id FROM core_app_dependencies
		WHERE dep_kind = $1 AND dep_id = $2 AND last_seen > now() - make_interval(secs => $3)
		ORDER BY conns DESC`, kind, depID, int(depFreshWindow.Seconds()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var app string
		if err := rows.Scan(&app); err != nil {
			return nil, err
		}
		out = append(out, app)
	}
	return out, rows.Err()
}
