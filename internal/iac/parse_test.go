package iac

// 用真实 terraform 的 JSON 形状做回归。这些结构是契约的一部分：
// terraform 升级改了字段，这里会先失败，而不是等到界面上显示「0 个变更」才发现。
// （曾经踩过：摘要算成 0，界面显示"没有变更"，实际有一条 destroy。）

import (
	"strings"
	"testing"
)

const planSample = `{
  "format_version": "1.2",
  "resource_changes": [
    {"address":"alicloud_vpc.main","mode":"managed","type":"alicloud_vpc","name":"main","change":{"actions":["create"]}},
    {"address":"alicloud_instance.web[0]","mode":"managed","type":"alicloud_instance","name":"web","change":{"actions":["update"]}},
    {"address":"alicloud_security_group_rule.old","mode":"managed","type":"alicloud_security_group_rule","name":"old","change":{"actions":["delete"]}},
    {"address":"alicloud_eip.nat","mode":"managed","type":"alicloud_eip","name":"nat","change":{"actions":["delete","create"]}},
    {"address":"data.alicloud_images.this","mode":"data","type":"alicloud_images","name":"this","change":{"actions":["read"]}},
    {"address":"alicloud_slb.lb","mode":"managed","type":"alicloud_slb","name":"lb","change":{"actions":["no-op"]}}
  ]
}`

func TestParseSummary(t *testing.T) {
	sum, err := ParseSummary([]byte(planSample))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if sum.Add != 1 {
		t.Errorf("add = %d，期望 1", sum.Add)
	}
	// update + replace 都算 change：replace 也算 destroy 的话，界面数字会和
	// terraform 自己的汇总对不上。
	if sum.Change != 2 {
		t.Errorf("change = %d，期望 2", sum.Change)
	}
	if sum.Destroy != 1 {
		t.Errorf("destroy = %d，期望 1", sum.Destroy)
	}
	if len(sum.Changes) != 4 {
		t.Fatalf("明细 = %d 条，期望 4（data read 与 no-op 不计）", len(sum.Changes))
	}
	// 删除排最前：打开计划第一眼应该看到风险最大的
	if sum.Changes[0].Actions != "delete" {
		t.Errorf("第一条应是 delete，实际 %q", sum.Changes[0].Actions)
	}
}

func TestParseSummaryNoChanges(t *testing.T) {
	sum, err := ParseSummary([]byte(`{"resource_changes":[]}`))
	if err != nil {
		t.Fatalf("空计划不该报错: %v", err)
	}
	if sum.Add+sum.Change+sum.Destroy != 0 {
		t.Errorf("空计划计数应为 0")
	}
}

const stateSample = `{
  "version": 4,
  "serial": 42,
  "values": {
    "root_module": {
      "resources": [
        {"address":"alicloud_vpc.main","mode":"managed","type":"alicloud_vpc","name":"main",
         "values":{"id":"vpc-123","region":"cn-hangzhou","name":"prod","cidr_block":"10.0.0.0/16","password":"should-not-leak"}}
      ],
      "child_modules": [
        {"address":"module.db","resources":[
          {"address":"module.db.alicloud_db_instance.this","mode":"managed","type":"alicloud_db_instance","name":"this",
           "values":{"id":"rm-456","engine":"MySQL","engine_version":"8.0","account_password":"should-not-leak"}}
        ]}
      ]
    }
  }
}`

func TestParseResources(t *testing.T) {
	rs, err := ParseResources([]byte(stateSample))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(rs) != 2 {
		t.Fatalf("资源数 = %d，期望 2（含子模块）", len(rs))
	}
	if rs[0].ID != "vpc-123" || rs[0].Region != "cn-hangzhou" {
		t.Errorf("根资源字段不对: %+v", rs[0])
	}
	// 白名单之外的字段必须丢掉：state 里有明文密码，整份入库等于前面所有保护白做
	if _, ok := rs[0].Attrs["cidr_block"]; ok {
		t.Errorf("非白名单字段 cidr_block 不应入库")
	}
	if _, ok := rs[0].Attrs["password"]; ok {
		t.Errorf("密码字段泄漏进快照")
	}
	if _, ok := rs[1].Attrs["account_password"]; ok {
		t.Errorf("子模块里的密码字段泄漏进快照")
	}
	if rs[1].Attrs["engine"] != "MySQL" {
		t.Errorf("子模块资源未解析: %+v", rs[1])
	}
}

func TestStateSerial(t *testing.T) {
	if got := StateSerial([]byte(stateSample)); got != 42 {
		t.Errorf("serial = %d，期望 42", got)
	}
}

// for_each 出来的实例 name 都是 "this"，只存 name 会让资源快照主键冲突。
func TestParseResourcesUsesAddress(t *testing.T) {
	raw := []byte(`{"values":{"root_module":{"resources":[
      {"address":"alicloud_vswitch.this[\"cn-hangzhou-h\"]","mode":"managed","type":"alicloud_vswitch","name":"this","values":{"id":"vsw-h"}},
      {"address":"alicloud_vswitch.this[\"cn-hangzhou-i\"]","mode":"managed","type":"alicloud_vswitch","name":"this","values":{"id":"vsw-i"}}
    ]}}}`)
	rs, err := ParseResources(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 {
		t.Fatalf("应有 2 个资源，实际 %d", len(rs))
	}
	if rs[0].Name == rs[1].Name {
		t.Fatalf("两个实例的名字不能相同: %q", rs[0].Name)
	}
	if !strings.Contains(rs[0].Name, "cn-hangzhou-h") {
		t.Errorf("名字里应带索引，实际 %q", rs[0].Name)
	}
}

func TestParseDrift(t *testing.T) {
	raw := []byte(`{"resource_drift":[
      {"address":"module.ecs.alicloud_security_group_rule.ingress[\"0\"]","type":"alicloud_security_group_rule","change":{"actions":["delete"]}},
      {"address":"module.ecs.alicloud_instance.this","type":"alicloud_instance","change":{"actions":["update"]}}
    ]}`)
	cs, err := ParseDrift(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 {
		t.Fatalf("应有 2 条漂移，实际 %d", len(cs))
	}
	if cs[0].Actions != "delete" || cs[1].Actions != "update" {
		t.Errorf("动作映射不对: %s / %s", cs[0].Actions, cs[1].Actions)
	}
	if !strings.Contains(cs[0].Address, "security_group_rule") {
		t.Errorf("地址丢了: %s", cs[0].Address)
	}

	// 没有漂移时必须是空切片，不能是 nil（前端按长度判断）
	empty, err := ParseDrift([]byte(`{}`))
	if err != nil || len(empty) != 0 {
		t.Fatalf("空计划应返回空切片: %v %v", empty, err)
	}
}
