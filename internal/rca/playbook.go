package rca

// 排查手册：按告警类型分层的「该看什么、常见误判」。
//
// 与全局 prompt 的分工：全局 prompt 只放「所有告警都适用」的纪律（时间换算、
// 因果方向、标签形态）；具体类型的排查路径放 rca_playbook，按规则名正则
// 匹配后按需加载。这样模型每一步读到的都是相关内容，而不是一锅粥。
//
// 本期没有管理页：手册用 SQL 维护（portal 的经验是这类内容要反复试，
// 形状稳定前做页面是浪费）。表结构已带 updated_by，将来加页面不用迁移。

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

type playbook struct {
	Name      string
	Body      string
	DependsOn string
	// Dependency 是否是「按依赖补齐」带进来的（而不是规则名命中）。
	// 只用于 prompt 里区分措辞：不说明来源，模型会奇怪「我没命中这类告警，
	// 为什么给我这份手册」，进而怀疑告警本身判断错了。
	Dependency bool
}

// componentKeywords 组件 key → 手册名里用来定位那本手册的关键词。
// 用名称匹配而不是再加一列 id：手册本身就是按组件命名的一份文档，
// 再加一张关联表维护成本远大于收益。
var componentKeywords = map[string]string{
	"redis":    "redis",
	"postgres": "postgres",
}

// playbooks 加载排查手册，两段拼起来：
//
//  1. 按告警规则名匹配，最多 2 条。限 2 条：手册之间会互相干扰，命中五六条时
//     模型倾向于「每条都提一句」，结论反而更散。
//  2. 依赖补齐：命中手册若声明了 depends_on，且 **preflight 探测到该组件异常**，
//     把它对应的组件手册也带上（最多 2 条）。
//
// 第 2 段解决的是「规则名匹配天然覆盖不到被监测对象依赖的中间件」：
// 应用 5xx 的根因可能是 Redis 集群失联，但规则名里永远不会出现 redis。
// 加「探测到异常才加载」，是为了不每次 5xx 都背上几千字的中间件手册——
// 组件好好的时候，那份手册只会稀释注意力。
func (s *Service) playbooks(ctx context.Context, cluster string, ruleNames []string, badComponents map[string]bool) []playbook {
	if len(ruleNames) == 0 {
		return nil
	}
	direct := s.matchPlaybooks(ctx, ruleNames, 2)
	return append(direct, s.dependencyPlaybooks(ctx, cluster, direct, badComponents)...)
}

// matchPlaybooks 按规则名正则匹配手册。
func (s *Service) matchPlaybooks(ctx context.Context, ruleNames []string, limit int) []playbook {
	rows, err := s.db.Query(ctx, `
		SELECT p.name, p.body, p.depends_on FROM rca_playbook p
		WHERE p.enabled AND p.match_pattern <> ''
		  AND EXISTS (SELECT 1 FROM unnest($1::text[]) AS r WHERE r ~ p.match_pattern)
		ORDER BY p.priority DESC, p.updated_at DESC
		LIMIT $2`, ruleNames, limit)
	if err != nil {
		// 手册加载失败不该让整次调查失败：少一份参考而已
		logx.Error("加载排查手册失败", "err", err)
		return nil
	}
	defer rows.Close()
	var out []playbook
	for rows.Next() {
		var p playbook
		if err := rows.Scan(&p.Name, &p.Body, &p.DependsOn); err != nil {
			logx.Error("读取排查手册失败", "err", err)
			return out
		}
		out = append(out, p)
	}
	return out
}

// dependencyPlaybooks 按已命中的手册补齐组件手册。
//
// 依赖成不成立由运行时探测决定（这个集群真有 redis 且异常才加载 Redis 手册），
// 不是照着「本平台一定有中间件」写死。
func (s *Service) dependencyPlaybooks(ctx context.Context, cluster string, matched []playbook, badComponents map[string]bool) []playbook {
	if len(matched) == 0 || s.cfg.MetricsURL == "" || cluster == "" {
		return nil
	}
	// 只取 preflight 判定为异常、且本手册真的依赖的组件。
	// 没有 preflight 结果（未配 VM）时一个都不取：这时「该组件健康」无从判断，
	// 宁可少给一份手册，也不要把无关的大段内容塞进 prompt。
	var wanted []string
	for _, c := range dependencyComponents(matched) {
		if badComponents[c] {
			wanted = append(wanted, c)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	loaded := map[string]bool{}
	for _, p := range matched {
		loaded[p.Name] = true
	}

	var out []playbook
	for _, comp := range wanted {
		if len(out) >= 2 {
			break
		}
		kw, ok := componentKeywords[comp]
		if !ok {
			continue
		}
		var p playbook
		err := s.db.QueryRow(ctx, `
			SELECT name, body, depends_on FROM rca_playbook
			WHERE enabled AND lower(name) LIKE '%' || $1 || '%'
			ORDER BY priority DESC, updated_at DESC LIMIT 1`, kw).
			Scan(&p.Name, &p.Body, &p.DependsOn)
		if err != nil {
			// ErrNoRows 是常态（没维护那本手册），不值得打日志
			if !errors.Is(err, pgx.ErrNoRows) {
				logx.Errorf("加载依赖手册失败 comp=%s: %v", comp, err)
			}
			continue
		}
		if loaded[p.Name] {
			continue
		}
		loaded[p.Name] = true
		p.Dependency = true
		out = append(out, p)
	}
	return out
}

// dependencyComponents 把若干手册的 depends_on 合并成一个去重、有序的组件列表。
//
// 单独抽成纯函数是为了能单测：这段容错（空值、空格、大小写、重复声明）
// 出错的表现是「依赖手册静默不加载」，在线上一声不响。
func dependencyComponents(matched []playbook) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range matched {
		for _, d := range strings.Split(p.DependsOn, ",") {
			d = strings.ToLower(strings.TrimSpace(d))
			if d == "" || seen[d] {
				continue
			}
			seen[d] = true
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}
