package db

import (
	"strings"
	"testing"
)

// 这条检查是一次真实事故的产物：作业域的三个迁移差点和 0022_idcs / 0023_rename_busi_to_team
// 撞号。同号时要么被静默跳过（表不建，错误留在运行期），要么中途撞主键让服务起不来。
func TestCheckDuplicateVersions(t *testing.T) {
	ok := []migration{
		{version: 1, name: "0001_init.sql"},
		{version: 2, name: "0002_core.sql"},
	}
	if err := checkDuplicateVersions(ok); err != nil {
		t.Fatalf("不重复却报错: %v", err)
	}

	dup := []migration{
		{version: 22, name: "0022_idcs.sql"},
		{version: 22, name: "0022_job_channel.sql"},
	}
	err := checkDuplicateVersions(dup)
	if err == nil {
		t.Fatal("同版本号必须报错")
	}
	// 报错要能直接定位：说出是哪两个文件
	for _, want := range []string{"0022_idcs.sql", "0022_job_channel.sql"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("报错应包含 %s，实际 %v", want, err)
		}
	}
}
