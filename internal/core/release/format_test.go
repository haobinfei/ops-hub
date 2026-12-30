package release

import "testing"

func TestExpandKeyTemplate(t *testing.T) {
	if got := ExpandKeyTemplate("zhulong.chartVersion.next.<component>", "api"); got != "zhulong.chartVersion.next.api" {
		t.Fatalf("展开结果不对：%s", got)
	}
	// 单组件 / 无占位符：原样返回
	if got := ExpandKeyTemplate("serving.chartVersion.next", "serving"); got != "serving.chartVersion.next" {
		t.Fatalf("无占位符应原样返回：%s", got)
	}
	if got := ExpandKeyTemplate("", "x"); got != "" {
		t.Fatalf("空模板应返回空：%q", got)
	}
	if got := ExpandKeyTemplate("a.<component>.b", ""); got != "a.<component>.b" {
		t.Fatalf("空组件 id 不应替换：%s", got)
	}
	if !NeedsComponentTemplate(4) || NeedsComponentTemplate(1) {
		t.Fatal("只有多组件才需要 <component> 占位符")
	}
}

func TestCommitMessages(t *testing.T) {
	if got := CommitMessage("serving", "0.8.0", "R-1042"); got != "release(serving): next+main 0.8.0 (R-1042)" {
		t.Fatalf("commit message 不符：%s", got)
	}
	if got := RollbackMessage("serving", "0.7.0", "R-1042"); got != "rollback(serving): next+main 0.7.0 (R-1042)" {
		t.Fatalf("rollback message 不符：%s", got)
	}
}

func TestConverged(t *testing.T) {
	if !Converged("Synced", "Healthy", "0.8.0", "0.8.0") {
		t.Fatal("Synced+Healthy+版本一致应判收敛")
	}
	if Converged("OutOfSync", "Healthy", "0.8.0", "0.8.0") ||
		Converged("Synced", "Progressing", "0.8.0", "0.8.0") ||
		Converged("Synced", "Healthy", "0.7.0", "0.8.0") {
		t.Fatal("任一条件不满足都不算收敛")
	}
}

func TestVerdictRules(t *testing.T) {
	if !ValidVerdict(VerdictPass) || !ValidVerdict(VerdictFail) || !ValidVerdict(VerdictInconclusive) {
		t.Fatal("三种结论应合法")
	}
	if ValidVerdict("OK") || ValidVerdict("") {
		t.Fatal("乱写的结论不合法")
	}
	if !CanReleaseOnVerdict(VerdictPass) {
		t.Fatal("PASS 才能放行")
	}
	if CanReleaseOnVerdict(VerdictInconclusive) || CanReleaseOnVerdict(VerdictFail) {
		t.Fatal("INCONCLUSIVE 不算通过，FAIL 更不能放行")
	}
}

func TestValidators(t *testing.T) {
	for _, id := range []string{"serving", "zhulong", "billing-2", "a"} {
		if !ValidAppID(id) {
			t.Errorf("应合法：%s", id)
		}
	}
	for _, id := range []string{"", "Serving", "a_b", "-a", "a-", "a/b", "123456789012345678901234567890123"} {
		if ValidAppID(id) {
			t.Errorf("应不合法：%q", id)
		}
	}
	if !ValidVersionMode("locked") || !ValidVersionMode("independent") || ValidVersionMode("single") {
		t.Fatal("versionMode 只认 locked / independent")
	}
	if !ValidAuthMode("ssh") || !ValidAuthMode("token") || !ValidAuthMode("basic") || ValidAuthMode("pat") {
		t.Fatal("auth mode 只认 ssh / token / basic")
	}
}

func TestCommitMessagesSingleSide(t *testing.T) {
	if got := CommitMessageForSide(false, "serving", "0.8.0", "R-1042"); got != "release(serving): next+main 0.8.0 (R-1042)" {
		t.Fatalf("两侧 message 不符：%s", got)
	}
	if got := CommitMessageForSide(true, "authsphere", "0.3.2", "R-1042"); got != "release(authsphere): main 0.3.2 (R-1042)" {
		t.Fatalf("单侧 message 不符：%s", got)
	}
	if got := RollbackMessageForSide(true, "authsphere", "0.3.1", "R-1042"); got != "rollback(authsphere): main 0.3.1 (R-1042)" {
		t.Fatalf("单侧回滚 message 不符：%s", got)
	}
}
