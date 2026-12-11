package rca

// 排查手册（rca_playbook）的读写与校验 —— US-602 的配置面。
//
// 原注释写着"本期没有管理页，手册用 SQL 维护"。那条决定的前提是
// "形状稳定前做页面是浪费"；现在形状已经稳定（0030 建表、depends_on /
// match_pattern / priority 三个维度都没再变过），而"只能写 SQL"让
// 调整一份手册要走一次数据库、没有 diff、没有权限记录。
//
// 与 fault_branches 同样的理由把校验放在写入侧：读路径的容错是**静默**的 ——
// matchPlaybooks 遇到非法正则会 logx.Error 后返回 nil，表现是
// "手册存在、但永远不被加载"，与"这次故障恰好没有匹配的手册"完全同形。

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// PlaybookRow 是 rca_playbook 的一行（管理页用的形状）。
//
// 与内部 playbook 结构体的区别：那个只带 prompt 需要的字段（name/body/
// depends_on/dependency），这里要带上管理页需要的 id / 匹配模式 / 优先级 /
// 启用状态 / 更新人 / 时间。
type PlaybookRow struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	MatchPattern string `json:"match_pattern"`
	Body         string `json:"body"`
	Priority     int    `json:"priority"`
	Enabled      bool   `json:"enabled"`
	DependsOn    string `json:"depends_on"`
	UpdatedBy    string `json:"updated_by"`
	UpdatedAt    string `json:"updated_at"`
	CreatedAt    string `json:"created_at"`
}

// SupportedComponents 返回「依赖补齐」目前支持的组件 key。
//
// 这份清单必须是 componentKeywords 的键集本身，不能另抄一份：
// dependencyPlaybooks 里写的是 `kw, ok := componentKeywords[comp]; if !ok { continue }`，
// 所以 depends_on 里写了一个不支持的组件名（比如 mysql）时，那一项会被**静默跳过** ——
// 手册里白纸黑字写着"依赖 MySQL 手册"，而运行时一份都不会补。
// 校验侧引用同一份 map，才能保证"能存进去的"与"运行时认识"是同一个集合。
func SupportedComponents() []string {
	out := make([]string, 0, len(componentKeywords))
	for k := range componentKeywords {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ValidatePlaybook 校验一份手册配置，返回可直接落库的规范形式。
func ValidatePlaybook(p PlaybookRow) (PlaybookRow, error) {
	p.Name = strings.TrimSpace(p.Name)
	p.MatchPattern = strings.TrimSpace(p.MatchPattern)
	p.DependsOn = normalizeComponents(p.DependsOn)

	if p.Name == "" {
		return PlaybookRow{}, fmt.Errorf("手册名必填")
	}
	if strings.TrimSpace(p.Body) == "" {
		// 空正文的手册加载进 prompt 只会占位置、稀释注意力。
		// 想停用它应该用「启用」开关，而不是留一份空文档。
		return PlaybookRow{}, fmt.Errorf("正文不能为空（想停用请关掉「启用」）")
	}
	// 匹配模式允许为空：空 = 不自动匹配，只靠别的册子的 depends_on 引进来。
	if p.MatchPattern != "" {
		if err := validateRegexp(p.MatchPattern); err != nil {
			return PlaybookRow{}, err
		}
	}
	// depends_on 里出现不支持的组件 → 拒绝，并列出支持的值。
	// 放过它等于让配置说谎：页面上写着依赖，运行时静默不补。
	if bad := unsupportedComponents(p.DependsOn); len(bad) > 0 {
		return PlaybookRow{}, fmt.Errorf("依赖组件 %s 不被支持（目前只有 %s）；"+
			"写进来也不会生效 —— 依赖补齐只认这几个 key",
			strings.Join(bad, "、"), strings.Join(SupportedComponents(), "、"))
	}
	return p, nil
}

// validateRegexp 对匹配模式做基本语法校验。
//
// ⚠️ 这是**近似**校验，不是等价校验：PG 的 `~` 用的是 POSIX ARE，
// Go 用的是 RE2。两者对 `括号配对 / 量词悬空 / 字符类未闭合` 这类**语法**错误
// 的判定一致，所以能挡掉绝大多数笔误；但对少数高级构造（如反向引用 \1、
// 某些转义）的接受度不同 —— RE2 拒绝的，PG 可能接受。
//
// 选近似而不是不校验：不校验的话写错正则在读路径只是 logx.Error +
// 返回 nil（手册静默不加载），是"看不见的失效"；近似校验的偏差方向是
// **误报**（PG 本可接受的写法被拒），那是一条能立刻看到的报错，
// 代价远比静默失效低。
func validateRegexp(pattern string) error {
	if _, err := regexp.Compile(pattern); err != nil {
		return fmt.Errorf("匹配模式不是合法正则: %v（提示：这是对告警规则名做的正则匹配，"+
			"写 `OOM|oom` 而不是 `*OOM*`）", err)
	}
	return nil
}

// normalizeComponents 规整逗号分隔的组件列表：去空格、转小写、去重、排序。
//
// 与 dependencyComponents（读路径）保持同样的归一化口径 —— 那边对
// depends_on 做的是 split(",") + ToLower + TrimSpace + 去重。
// 两边不一致会出现"存的时候是 `Redis`、读的时候匹配得上、但校验说它不支持"。
func normalizeComponents(s string) string {
	seen := map[string]bool{}
	var out []string
	for _, d := range strings.Split(s, ",") {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func unsupportedComponents(normalized string) []string {
	var bad []string
	for _, c := range strings.Split(normalized, ",") {
		if c == "" {
			continue
		}
		if _, ok := componentKeywords[c]; !ok {
			bad = append(bad, c)
		}
	}
	return bad
}

// ------------- 读写 -------------

// playbookCols 是管理页的列清单。
// 单独抽出来是为了让 SELECT 的列清单只有一处（本项目在
// "列清单与 scan 不匹配"上出过 500 级事故，见 PRD 05 #19）。
//
// ⚠️ 两个时间列**必须走 to_char**：PlaybookRow 里它们声明成 string，
// 而 pgx 的 timestamptz codec 只认 TimestamptzScanner（只有 *time.Time 实现），
// 裸列扫进 *string 得到的是 scanPlanFail —— 整条查询直接报
// "cannot scan timestamptz into *string"，接口只回一句"查询失败"。
//
// 这是 2026-12-11 生产实测抓到的真实缺陷（/api/v1/config/playbooks 500）：
// 全仓其它 8 处 string 接时间列都是 to_char，只有这里漏了；
// 同批上线的 config/branches 没炸，是因为 fault_branches 压根没有时间列 ——
// 抄它的写法不会暴露这个问题，所以别照抄隔壁。
const playbookCols = `id::text, name, match_pattern, body, priority, enabled,
	depends_on, updated_by,
	to_char(created_at, 'YYYY-MM-DD HH24:MI:SS') AS created_at,
	to_char(updated_at, 'YYYY-MM-DD HH24:MI:SS') AS updated_at`

// ListPlaybooks 读全部手册（含停用的）—— 停用的也要能在页面上看到并重新启用。
func (s *Service) ListPlaybooks(ctx context.Context) ([]PlaybookRow, error) {
	// ORDER BY 限定表名：不加的话会解析到上面 to_char 的输出别名，
	// 排序就变成"按格式化后的字符串"——此刻恰好等价，但那是依赖
	// 格式可字典序排列，改格式（比如加时区后缀）就会静默改变顺序。
	rows, err := s.db.Query(ctx, `SELECT `+playbookCols+`
		FROM rca_playbook ORDER BY priority DESC, rca_playbook.updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlaybookRow{}
	for rows.Next() {
		var p PlaybookRow
		if err := rows.Scan(&p.ID, &p.Name, &p.MatchPattern, &p.Body, &p.Priority, &p.Enabled,
			&p.DependsOn, &p.UpdatedBy, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpsertPlaybook 按 name 保存一份手册（校验通过才落库）。
//
// 按 name 而不是 id 做冲突键：name 在表上就是 UNIQUE，而管理页是"新建/编辑
// 一份手册"的心智模型 —— 用 id 的话，改名字会变成新建一条、旧的留着，
// 于是同一份手册在库里出现两份、prompt 里各带一份。
func (s *Service) UpsertPlaybook(ctx context.Context, p PlaybookRow, updatedBy string) error {
	p, err := ValidatePlaybook(p)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `
		INSERT INTO rca_playbook (name, match_pattern, body, priority, enabled, depends_on, updated_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (name) DO UPDATE
		SET match_pattern=$2, body=$3, priority=$4, enabled=$5, depends_on=$6,
		    updated_by=$7, updated_at=now()`,
		p.Name, p.MatchPattern, p.Body, p.Priority, p.Enabled, p.DependsOn, updatedBy)
	return err
}

// UpsertPlaybookFromSuggestion 是一键采纳模型建议时的入口（US-801）。
//
// 与 UpsertPlaybook 的**唯一**差别是 updated_by 的写法：采纳落地必须能看出
// "这份手册是模型写的、谁点的采纳"。不记的话，事后看到一份写得奇怪的手册
// 无从判断是人写的还是模型写的 —— 而这正是评估模型质量时需要的数据。
//
// 校验与写入完全复用 UpsertPlaybook（**不另写一份**）：模型给的 payload
// 同样要过 ValidatePlaybook（空正文、非法正则、不支持的 depends_on 都要拦）。
// 另写一份的话，管理页能拦住的坏值从采纳这条路就漏进去了，
// 而症状是"手册存进去了、运行时永远不加载"（读路径对非法正则是静默返回 nil）。
func (s *Service) UpsertPlaybookFromSuggestion(ctx context.Context, p PlaybookRow, adoptedBy string) error {
	by := strings.TrimSpace(adoptedBy)
	if by == "" {
		by = "unknown"
	}
	return s.UpsertPlaybook(ctx, p, "model:"+by+"（采纳模型建议）")
}

// DeletePlaybook 按 name 删除一份手册。
//
// 返回受影响行数：调用方要能区分"删掉了"和"这个名字本来就不存在"。
// 静默成功会让页面上"点了删除没反应"看起来像权限问题。
func (s *Service) DeletePlaybook(ctx context.Context, name string) (int64, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM rca_playbook WHERE name=$1`, name)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
