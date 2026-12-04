// Package inventory 从云上拉资源清单。
//
// 存在的理由：Terraform 只能看见 state 里的资源，"云端有、state 里没有"的账外资源
// 它永远发现不了。拓扑上要标出「未纳管」，就必须自己调 Describe*。
package inventory

import "sort"

// Type 是可同步的一种资源。
//
// 做成表而不是 if：类型会一直加（RDS/Redis/OSS/SLB/ACK…），
// 每加一类只应该多一行配置 + 一个归一化函数。
type Type struct {
	Key      string // vpc / vswitch / security_group / ecs
	Label    string // 界面上的名字
	Category string // 网络 / 计算 / 存储 / 数据库 / 容器
	API      string // DescribeVpcs
	Version  string // 2016-04-28
	Endpoint string // https://vpc.aliyuncs.com
	// 云上"没有权限"时该报什么：阿里云在这种情况下返回 Forbidden.*，
	// 如果当成空列表，界面会显示"这个账号没有资源"——最典型的假绿。
	PermissionCodes []string
}

// Catalog 是当前支持的资源类型。
//
// 顺序就是界面上的分组顺序：先网络骨架，再计算，再存储/数据库。
var Catalog = []Type{
	{Key: "vpc", Label: "VPC", Category: "网络", API: "DescribeVpcs", Version: "2016-04-28",
		Endpoint: "https://vpc.aliyuncs.com", PermissionCodes: []string{"Forbidden.RAM", "Forbidden", "NoPermission"}},
	{Key: "vswitch", Label: "交换机", Category: "网络", API: "DescribeVSwitches", Version: "2016-04-28",
		Endpoint: "https://vpc.aliyuncs.com", PermissionCodes: []string{"Forbidden.RAM", "Forbidden", "NoPermission"}},
	// 安全组虽然属于"网络"分类，接口却在 ECS 上（vpc 端点不认 DescribeSecurityGroups，
	// 会返回 InvalidAction.NotFound）。分类是给界面看的，端点是给调用看的，两者不必一致。
	{Key: "security_group", Label: "安全组", Category: "网络", API: "DescribeSecurityGroups", Version: "2014-05-26",
		Endpoint: "https://ecs.aliyuncs.com", PermissionCodes: []string{"Forbidden.RAM", "Forbidden", "NoPermission"}},
	{Key: "ecs", Label: "云服务器", Category: "计算", API: "DescribeInstances", Version: "2014-05-26",
		Endpoint: "https://ecs.aliyuncs.com", PermissionCodes: []string{"Forbidden.RAM", "Forbidden", "NoPermission"}},
}

// DefaultKeys 是默认同步的范围：网络 + 计算。
// 其它类型按需打开——每多一类就是一组 API 调用和一组权限要求。
func DefaultKeys() []string {
	return []string{"vpc", "vswitch", "security_group", "ecs"}
}

// Enabled 把账号里的配置（可能是空）解析成要跑的类型。
func Enabled(keys []string) []Type {
	if len(keys) == 0 {
		keys = DefaultKeys()
	}
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	var out []Type
	for _, t := range Catalog {
		if want[t.Key] {
			out = append(out, t)
		}
	}
	return out
}

// Keys 返回目录里所有类型 key，供接口校验客户端提交的范围。
func Keys() []string {
	out := make([]string, 0, len(Catalog))
	for _, t := range Catalog {
		out = append(out, t.Key)
	}
	sort.Strings(out)
	return out
}
