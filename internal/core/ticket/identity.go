package ticket

import "github.com/haobinfei/ops-hub/internal/core/alertkind"

// 告警的分组身份（合并键的原料）。
//
// 为什么单独抽出来：merge_key 是分组唯一的可重算依据，但它只存在
// `core_incidents.merge_key` 上 —— **工单表里没有这一列**（工单可以换实例，
// 实例的键还随锚点升级变化）。人工并回要校验「目标实例与这张单同键」，
// 只能按建单时的同一套口径从告警标签重算。
//
// 如果 core 层自己再写一份取 dims / dep / scope 的逻辑，那 dimsOf、depOf
// 一改就**静默漂移**：重算出来的键对不上真实实例，校验要么永远拒绝
// （功能等于没做），要么换成兜底放行（校验等于没做）。所以口径只在
// 这里一份：Ingest 写路径与并回校验都调 IdentityOf。

// AlertIdentity 是一条告警提交给归属引擎的全部分组字段
// （与 Ingest 传给 IncidentResolver.Resolve 的那组字段逐项对应）。
type AlertIdentity struct {
	Class     string
	Dims      map[string]string
	Scope     string
	Dep       string
	EventRule bool
}

// IdentityOf 按建单口径从一条告警算出分组身份。
//
// ruleID 由调用方给出（告警自带的规则 id）——分组身份以规则 id 为锚点。
func IdentityOf(ev AlertEvent, ruleID string) AlertIdentity {
	if ruleID == "" {
		ruleID = ev.RuleID
	}
	return AlertIdentity{
		Class:     ruleID,
		Dims:      dimsOf(ev),
		Scope:     scopeOf(ev),
		Dep:       depOf(ev),
		EventRule: alertkind.IsEventRule(ev.RuleName),
	}
}

// KeyedAlert 是「要从告警标签重算 merge_key」需要的最小事实。
//
// 与 AlertEvent 分开而不是直接复用它：重算时手里只有库里读出来的四列
// （rule_name / target / alert_labels / class），没有 Title、At 这些
// 建单时才有的东西 —— 用一个"看起来什么都有"的结构会逼调用方编造空值。
type KeyedAlert struct {
	RuleName string
	Target   string
	Labels   map[string]string
	// Class 是规则 id，同 IdentityOf。
	Class string
}

// IdentityOfRow 按建单口径从「工单里存的告警事实」重算分组身份。
//
// 与 IdentityOf 共用 dimsOf / scopeOf / depOf：**重算口径必须与建单时
// 同一份代码**。另写一份的话，dimsOf 一改就静默漂移 —— 重算出来的键
// 对不上真实实例，同键校验要么永远拒绝（功能等于没做），要么被兜底
// 放行（校验等于没做）。
func IdentityOfRow(a KeyedAlert) AlertIdentity {
	return IdentityOf(AlertEvent{
		RuleName: a.RuleName,
		Target:   a.Target,
		Labels:   a.Labels,
	}, a.Class)
}
