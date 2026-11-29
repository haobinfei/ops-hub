package alertengine

import (
	"strconv"
	"testing"
	"time"
)

// ParseStateKey 与 stateKey 是一对隐式契约：改了写入格式必须同步改解析。
// 这里能直接测，不必连 Redis。
func TestParseStateKey(t *testing.T) {
	cases := []struct {
		key     string
		ruleID  string
		fp      string
		ok      bool
		comment string
	}{
		{"alertengine:for:10eeaa96c7e6:e4f3abd9d0e021c7", "10eeaa96c7e6", "e4f3abd9d0e021c7", true, "正常"},
		{"alertengine:for:zzzselftest:", "", "", false, "指纹为空（脚本写坏的残留）"},
		{"alertengine:for::abc", "", "", false, "规则 ID 为空"},
		{"alertengine:for:onlyruleid", "", "", false, "没有分隔符"},
		{"alertengine:series:10eeaa96c7e6", "", "", false, "别的 key 前缀不能误认"},
		{"alertengine:for:a:b:c", "a", "b:c", true, "指纹里出现冒号：只按第一个冒号切"},
	}
	for _, c := range cases {
		ruleID, fp, ok := ParseStateKey(c.key)
		if ok != c.ok || ruleID != c.ruleID || fp != c.fp {
			t.Errorf("%s（%q）：得到 (%q,%q,%v)，期望 (%q,%q,%v)",
				c.comment, c.key, ruleID, fp, ok, c.ruleID, c.fp, c.ok)
		}
	}
}

func TestMsToTime(t *testing.T) {
	if !msToTime("").IsZero() {
		t.Error("空串应返回零值（老数据没有 last_eval）")
	}
	if !msToTime("abc").IsZero() {
		t.Error("非法值应返回零值")
	}
	if !msToTime("0").IsZero() {
		t.Error("0 应返回零值")
	}
	ms := time.Date(2026, 11, 12, 1, 0, 0, 0, time.UTC).UnixMilli()
	if got := msToTime(strconv.FormatInt(ms, 10)); !got.Equal(time.UnixMilli(ms)) {
		t.Errorf("毫秒解析 = %v", got)
	}
}
