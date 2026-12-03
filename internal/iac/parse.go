package iac

// 解析 terraform 的 JSON 输出。所有函数都是纯函数（输入字节、输出结构），
// 这样能用真实 terraform 的样例输出做回归 —— 比在测试里起一个 cloud 便宜得多。
//
// 两条脱敏规则：
//   1. 摘要只留 address / type / actions，不留 before/after 的值；
//   2. 资源快照只留白名单字段，state 里的 password、private_key 一律不进库。

import (
	"encoding/json"
	"errors"
	"sort"
)

// MaxChanges 摘要里最多留多少条明细。计数永远准确，明细够判断「是不是我想的那几条」。
const MaxChanges = 50

type tfPlan struct {
	ResourceChanges []struct {
		Address string `json:"address"`
		Mode    string `json:"mode"`
		Type    string `json:"type"`
		Name    string `json:"name"`
		Change  struct {
			Actions []string `json:"actions"`
		} `json:"change"`
	} `json:"resource_changes"`
}

// ParseSummary 把 plan JSON 变成人类看的计数 + 明细。
//
// replace（delete+create）算 change 而不是 destroy：terraform 自己的汇总也这么算，
// 界面上两个数字对不上会让人怀疑平台漏了什么。
func ParseSummary(raw []byte) (Summary, error) {
	var p tfPlan
	if err := json.Unmarshal(raw, &p); err != nil {
		return Summary{}, err
	}
	if p.ResourceChanges == nil {
		return Summary{}, errors.New("不是 plan 输出：没有 resource_changes")
	}
	sum := Summary{Changes: make([]Change, 0, 8)}
	for _, rc := range p.ResourceChanges {
		if rc.Mode != "" && rc.Mode != "managed" {
			continue // data source 的 read 不算变更
		}
		act, ok := classify(rc.Change.Actions)
		if !ok {
			continue
		}
		switch act {
		case "create":
			sum.Add++
		case "delete":
			sum.Destroy++
		default:
			sum.Change++
		}
		if len(sum.Changes) < MaxChanges {
			sum.Changes = append(sum.Changes, Change{Address: rc.Address, Type: rc.Type, Actions: act})
		} else {
			sum.Truncated = true
		}
	}
	sort.SliceStable(sum.Changes, func(i, j int) bool {
		return actionRank(sum.Changes[i].Actions) < actionRank(sum.Changes[j].Actions)
	})
	return sum, nil
}

func classify(actions []string) (string, bool) {
	switch len(actions) {
	case 0:
		return "", false
	case 1:
		switch actions[0] {
		case "create":
			return "create", true
		case "update":
			return "update", true
		case "delete":
			return "delete", true
		}
		return "", false // no-op / read
	default:
		hasCreate, hasDelete := false, false
		for _, a := range actions {
			switch a {
			case "create":
				hasCreate = true
			case "delete":
				hasDelete = true
			}
		}
		if hasCreate && hasDelete {
			return "replace", true
		}
		return "", false
	}
}

// actionRank 让「删」排在「改」前面：打开计划第一眼应该看到风险最大的。
func actionRank(a string) int {
	switch a {
	case "delete":
		return 0
	case "replace":
		return 1
	case "update":
		return 2
	default:
		return 3
	}
}

// ---------- state → 资源快照 ----------

type tfState struct {
	Values struct {
		RootModule *tfModule `json:"root_module"`
	} `json:"values"`
}

type tfModule struct {
	Address      string     `json:"address"`
	Resources    []tfRes    `json:"resources"`
	ChildModules []tfModule `json:"child_modules"`
}

type tfRes struct {
	Address string         `json:"address"`
	Mode    string         `json:"mode"`
	Type    string         `json:"type"`
	Name    string         `json:"name"`
	Values  map[string]any `json:"values"`
}

// 只保留这些字段。要加字段先问一句：这个值会进前端、进导出吗？
// 会的话它就必须是可公开的。
var attrWhitelist = []string{
	"id", "arn", "name", "region", "availability_zone", "instance_type", "size",
	"private_ip", "public_ip", "engine", "engine_version", "tags",
}

// ParseResources 从 state JSON 抽出受管资源。
func ParseResources(raw []byte) ([]Resource, error) {
	var st tfState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	if st.Values.RootModule == nil {
		return []Resource{}, nil
	}
	var out []Resource
	walkModule(st.Values.RootModule, &out)
	return out, nil
}

func walkModule(m *tfModule, out *[]Resource) {
	for _, r := range m.Resources {
		if r.Mode != "" && r.Mode != "managed" {
			continue
		}
		// 用完整地址当名字，而不是 r.Name：
		//   for_each 生成的每个实例 name 都是 "this"，只留 name 会让
		//   core_iac_resources 的主键 (workspace_id, rtype, rname) 冲突，
		//   两个 vSwitch 只能存进去一个。同一模块里重名、跨模块重名同理。
		name := r.Address
		if name == "" {
			name = r.Name
		}
		res := Resource{Type: r.Type, Name: name, Attrs: map[string]any{}}
		for _, k := range attrWhitelist {
			v, ok := r.Values[k]
			if !ok || v == nil {
				continue
			}
			res.Attrs[k] = v
		}
		if v, ok := res.Attrs["id"].(string); ok {
			res.ID = v
		}
		if v, ok := res.Attrs["region"].(string); ok {
			res.Region = v
		}
		*out = append(*out, res)
	}
	for i := range m.ChildModules {
		walkModule(&m.ChildModules[i], out)
	}
}

// StateSerial 从 state JSON 读 serial。
//
// apply 前用它比对 plan 时的 serial：不一致说明别人动过 state，
// 这份 plan 已经过期（Terraform 自己也会拒，但我们希望报错更早、话更好懂）。
func StateSerial(raw []byte) int64 {
	var st struct {
		Serial int64 `json:"serial"`
	}
	_ = json.Unmarshal(raw, &st)
	return st.Serial
}

// ParseDrift 从 `terraform show -json` 的输出里取「刷新阶段发现的漂移」。
//
// 用 resource_drift 而不是 resource_changes：前者是「现实与 state 的差」，
// 后者是「计划要做的变更」。只做检测时，我们要的是前者 —— 后者一旦被当成
// 漂移明细，就会诱导人去 apply 一份本来不该存在的计划。
func ParseDrift(raw []byte) ([]Change, error) {
	var p struct {
		ResourceDrift []struct {
			Address string `json:"address"`
			Type    string `json:"type"`
			Change  struct {
				Actions []string `json:"actions"`
			} `json:"change"`
		} `json:"resource_drift"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	out := make([]Change, 0, len(p.ResourceDrift))
	for _, r := range p.ResourceDrift {
		out = append(out, Change{Address: r.Address, Type: r.Type, Actions: driftAction(r.Change.Actions)})
	}
	return out, nil
}

// driftAction 把 terraform 的 actions 数组压成一个词。
// refresh-only 里最常见的是 update（属性被人改了）和 delete（资源被删了）。
func driftAction(actions []string) string {
	for _, a := range actions {
		switch a {
		case "delete":
			return "delete"
		case "create":
			return "create"
		case "update":
			return "update"
		}
	}
	if len(actions) > 0 {
		return actions[0]
	}
	return "update"
}
