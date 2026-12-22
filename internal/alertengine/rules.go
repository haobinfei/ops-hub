// Package alertengine 自研的 PromQL 告警评估引擎（替代夜莺的评估部分）。
//
// 四个设计前提：
//  1. 规则**不走页面**，走配置即代码：YAML 进 Git → ConfigMap → 挂载热加载。
//     一个笔误不该让全站告警停摆，所以解析失败时保留上一份有效规则。
//  2. `for` 状态存 Redis（跨副本共享），不是内存——这样滚动更新/扩缩容时
//     计时不丢。条件不满足时必须主动 DEL，否则下次触发直接判 firing。
//  3. 多副本按 hash(rule_id) % N 分片，用 StatefulSet 的稳定序号取模，
//     不抢锁。状态在 Redis 里按 rule+fingerprint 存，不绑副本，所以重新
//     分配不丢计时。
//  4. 事件直接写 portal 库（复用 ticket.Ingest），不经 webhook——
//     同一把 advisory lock、同一个事务，多副本并发写同一团队不会各建一张单。
package alertengine

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Rule 一条评估规则。
type Rule struct {
	ID   string
	Name string
	Expr string
	For  time.Duration
	// Recover 条件恢复后要持续多久才算真恢复（防抖）。
	//
	// 0 = 立即恢复，与夜莺的 recover_duration=0 一致——双跑对比时行为才可比。
	// 要防"指标抖一下工单就关了又重开"，给 S1 规则配 60~120s。
	Recover  time.Duration
	Severity string
	TeamName string
	Cluster  string
	// Datasource 数据源：vm（默认）| loki。
	// loki 规则的 expr 必须带尾部比较条件（`> 10`）——LogQL 不认比较运算符，
	// 阈值由引擎拆出来自己算。没有比较条件的 loki 规则在加载时就会被拒。
	Datasource  string
	Labels      map[string]string
	Annotations map[string]string
	Enabled     bool

	// 收敛语义（ADR 0003 §2）。notify 必填；scope/signal 为空表示未声明，
	// 进覆盖缺口看板，发布不拦。runbook 取代旧 branches.
	Notify  string
	Scope   string
	Signal  string
	Runbook string
}

type ruleFile struct {
	TeamName   string `yaml:"team"`
	Cluster    string `yaml:"cluster"`
	Datasource string `yaml:"datasource"`
	Rules      []struct {
		ID          string            `yaml:"id"`
		Name        string            `yaml:"name"`
		Expr        string            `yaml:"expr"`
		For         string            `yaml:"for"`
		Recover     string            `yaml:"recover"`
		Severity    string            `yaml:"severity"`
		Labels      map[string]string `yaml:"labels"`
		Annotations map[string]string `yaml:"annotations"`
		Enabled     *bool             `yaml:"enabled"`
		Datasource  string            `yaml:"datasource"`
		Notify      string            `yaml:"notify"`
		Scope       string            `yaml:"scope"`
		Signal      string            `yaml:"signal"`
		Runbook     string            `yaml:"runbook"`
	} `yaml:"rules"`
}

var severityRe = regexp.MustCompile(`^S[1-3]$`)

// DefaultRecover 是规则没写 recover 时的默认防抖时长（ADR 0001 障碍 5 / ADR 0002）。
//
// 以前默认 0（「与夜莺的 recover_duration=0 一致，双跑对比时行为可比」）——
// 那是迁移期的可比性理由，不是防抖理由。恢复通知接线后，recover=0 的规则
// 会在指标回落那一轮立刻发 resolved、下一轮又 firing → 一片假「复发」。
const DefaultRecover = 5 * time.Minute

// LoadRules 读目录下所有 *.yaml。
//
// 校验是硬失败：id 重复、表达式为空、severity 非法都直接返回错误。
// 调用方（热加载器）拿到错误后应该**保留上一份有效规则**——配置错了
// 顶多让新规则不生效，不能把正在跑的规则一起清空。
func LoadRules(dir string) ([]Rule, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读规则目录 %s: %w", dir, err)
	}
	var (
		out  []Rule
		seen = map[string]string{} // id → 文件名，报冲突时能指出来
	)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names) // 顺序稳定，便于 diff 和报错复现

	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("读 %s: %w", name, err)
		}
		var f ruleFile
		if err := yaml.Unmarshal(raw, &f); err != nil {
			return nil, fmt.Errorf("%s 解析失败: %w", name, err)
		}
		for _, r := range f.Rules {
			id := strings.TrimSpace(r.ID)
			if id == "" {
				return nil, fmt.Errorf("%s：有规则缺 id（没有 id 就无法在 Redis 里定位它的 for 状态）", name)
			}
			if prev, dup := seen[id]; dup {
				return nil, fmt.Errorf("%s 与 %s 的规则 id 重复：%s", name, prev, id)
			}
			seen[id] = name

			if strings.TrimSpace(r.Expr) == "" {
				return nil, fmt.Errorf("%s/%s：expr 为空", name, id)
			}
			sev := strings.TrimSpace(r.Severity)
			if !severityRe.MatchString(sev) {
				return nil, fmt.Errorf("%s/%s：severity %q 非法（只允许 S1/S2/S3）", name, id, sev)
			}
			forDur, err := parseFor(r.For)
			if err != nil {
				return nil, fmt.Errorf("%s/%s：for %q 非法: %w", name, id, r.For, err)
			}
			// ADR 0001 障碍 5 / ADR 0002 决定三：recover 强制化。
			// 缺省给默认值（防抖第一道防线不能默认失守），**显式写 0 判校验失败**
			// —— 0 = 立即恢复，只会给抖动开后门（恢复通知一接线就是一片假「复发」）。
			recoverDur, err := parseFor(r.Recover)
			if err != nil {
				return nil, fmt.Errorf("%s/%s：recover %q 非法: %w", name, id, r.Recover, err)
			}
			if strings.TrimSpace(r.Recover) == "" {
				recoverDur = DefaultRecover
			} else if recoverDur <= 0 {
				return nil, fmt.Errorf("%s/%s：recover 不能为 0（防抖第一道防线；"+
					"要立即恢复会催生抖动的假「复发」通知）", name, id)
			}

			// 数据源：规则级优先，其次文件级（一个文件通常是同一类）
			ds := strings.TrimSpace(r.Datasource)
			if ds == "" {
				ds = strings.TrimSpace(f.Datasource)
			}
			if ds == "" {
				ds = "vm"
			}
			if ds != "vm" && ds != "loki" {
				return nil, fmt.Errorf("%s/%s：datasource %q 非法（只允许 vm / loki）", name, id, ds)
			}
			// loki 规则必须有比较条件，否则引擎无法判定"满足"
			if ds == "loki" {
				if _, ok := parseCondition(r.Expr); !ok {
					return nil, fmt.Errorf("%s/%s：loki 规则的 expr 必须带比较条件（如 > 10）——"+
						"LogQL 不支持比较运算符，阈值要由引擎拆出来算", name, id)
				}
			}

			enabled := true
			if r.Enabled != nil {
				enabled = *r.Enabled
			}
			group := strings.TrimSpace(f.TeamName)
			if group == "" {
				return nil, fmt.Errorf("%s：缺 team（告警要归到哪个团队建单）", name)
			}
			notify := strings.TrimSpace(r.Notify)
			if notify == "" {
				// 旧 YAML 没有收敛语义列：导入时默认建单档，不静默丢告警。
				notify = "ticket"
			}
			out = append(out, Rule{
				ID: id, Name: r.Name, Expr: r.Expr, For: forDur, Recover: recoverDur,
				Severity: sev, TeamName: group, Cluster: strings.TrimSpace(f.Cluster),
				Datasource: ds,
				Labels:     r.Labels, Annotations: r.Annotations, Enabled: enabled,
				Notify: notify, Scope: strings.TrimSpace(r.Scope),
				Signal: strings.TrimSpace(r.Signal), Runbook: r.Runbook,
			})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s 下没有可用规则", dir)
	}
	return out, nil
}

// parseFor 解析 for 时长。空串与 "0" 都表示立即触发。
func parseFor(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, nil
	}
	// 允许裸数字（秒），因为夜莺导出的规则里 for 是秒
	if n, err := time.ParseDuration(s); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("不能为负")
		}
		return n, nil
	}
	var secs int
	if _, err := fmt.Sscanf(s, "%d", &secs); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, nil
	}
	return 0, fmt.Errorf("无法解析")
}

// EnabledRules 过滤出启用的规则。
func EnabledRules(rules []Rule) []Rule {
	out := make([]Rule, 0, len(rules))
	for _, r := range rules {
		if r.Enabled {
			out = append(out, r)
		}
	}
	return out
}
