package core

import (
	"strings"
	"testing"
)

// 参数合并只认模板声明。
func TestMergeParams(t *testing.T) {
	schema := []ParamSpec{
		{K: "prefix", Label: "前缀", Required: true},
		{K: "dry", Label: "试运行", Default: "yes"},
	}

	if _, err := mergeParams(schema, map[string]string{}); err == nil {
		t.Fatal("缺必填项应该报错")
	} else if !strings.Contains(err.Error(), "前缀") {
		t.Fatalf("报错应点名是哪个字段：%v", err)
	}

	got, err := mergeParams(schema, map[string]string{"prefix": "session:"})
	if err != nil {
		t.Fatal(err)
	}
	if got["prefix"] != "session:" || got["dry"] != "yes" {
		t.Fatalf("默认值没填上：%v", got)
	}

	// 未知参数必须报错：模板改了参数名、前端还在提交旧名字时，
	// 静默忽略会变成「作业跑了但用的不是你以为的参数」。
	if _, err := mergeParams(schema, map[string]string{"prefix": "x", "old_name": "y"}); err == nil {
		t.Fatal("未知参数应该报错")
	}
}
