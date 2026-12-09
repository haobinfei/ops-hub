package notify

import (
	"os"
	"testing"
	"time"
)

// 把邮件模板落成文件，用浏览器打开人工看一遍。
// 模板好看不好看，测试断言不出来 —— 只能看一眼。
func TestWriteEmailPreviewFile(t *testing.T) {
	if os.Getenv("WRITE_PREVIEW") == "" {
		t.Skip("设 WRITE_PREVIEW=1 才生成预览文件")
	}
	m := Message{
		RootID: "i-demo", RootName: "pg-prod-01 连接打满", Kind: KindFiring, Severity: "S1",
		Category: "dependency", At: time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC),
		Title: "故障 · pg-prod-01 连接打满",
		Body:  "pg-prod-01 判定为根因，受影响 3 个应用。处置入口是根因实例的时间线。",
		Affected: []Affected{
			{App: "payment-gateway", Owner: "张伟"},
			{App: "order-api", Owner: "李娜"},
			{App: "user-center", Owner: "王强"},
		},
	}
	for _, k := range []Kind{KindFiring, KindEscalated, KindResolved} {
		m.Kind = k
		if err := os.WriteFile("/tmp/mail-"+string(k)+".html", []byte(renderEmailHTML(m)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
