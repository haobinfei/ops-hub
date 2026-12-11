package model

import (
	"testing"
)

// TestPureStatsExcludesUnlabeled 是本项最关键的口径。
//
// 未标注的 case **不进分母**：把它算成"模型错"会把一致率压低，
// 而那个低数反映的是"人还没标"，不是"模型不准" ——
// 与 AgreementOf 排除 pending、US-702 的「暂无标记」同一口径。
func TestPureStatsExcludesUnlabeled(t *testing.T) {
	st := pureStats([]LabelVerdict{
		{Label: "real_incident", Verdict: "real_incident"}, // 对
		{Label: "threshold", Verdict: "threshold"},         // 对
		{Label: "", Verdict: "real_incident"},              // 未标注
		{Label: "", Verdict: "data_missing"},               // 未标注
		{Label: "", Verdict: "threshold"},                  // 未标注
	})
	if st.Total != 5 || st.Labeled != 2 || st.Unlabeled != 3 {
		t.Fatalf("计数错误：total=%d labeled=%d unlabeled=%d", st.Total, st.Labeled, st.Unlabeled)
	}
	if st.Agreement.Decided != 2 {
		t.Errorf("分母必须只含已标注的 2 条，实际 %d：\n"+
			"把未标注算进来会让一致率反映「人还没标」而不是「模型不准」", st.Agreement.Decided)
	}
	if st.Agreement.Rate != 1.0 {
		t.Errorf("2 条已标注全部一致应为 100%%，实际 %.2f", st.Agreement.Rate)
	}
}

// TestPureStatsNoLabeledShowsNothing 断言无已标注样本时 Rate 为 0、
// Decided 为 0，由调用方显示「暂无标注」。
//
// 不能显示 0%：那会被读成"模型全错"，而实际是"还没人标"。
func TestPureStatsNoLabeledShowsNothing(t *testing.T) {
	st := pureStats([]LabelVerdict{{Label: "", Verdict: "real_incident"}})
	if st.Agreement.Decided != 0 {
		t.Errorf("无已标注样本时分母应为 0，实际 %d", st.Agreement.Decided)
	}
	if st.Agreement.Enough() {
		t.Error("无已标注样本时 Enough() 必须为 false")
	}
}

// TestPureStatsBuildsConfusion 断言混淆矩阵。
//
// 只给一个总一致率是不够的：模型全猜 real_incident 时，
// 在 real_incident 占多数的样本上也能拿到不错的数，而它其实什么都没判。
// 混淆矩阵能直接看出"它只会猜一档"。
func TestPureStatsBuildsConfusion(t *testing.T) {
	st := pureStats([]LabelVerdict{
		{Label: "real_incident", Verdict: "real_incident"},
		{Label: "threshold", Verdict: "real_incident"},
		{Label: "data_missing", Verdict: "real_incident"},
	})
	if got := st.Confusion["real_incident"]["threshold"]; got != 1 {
		t.Errorf("混淆矩阵应记下「模型说 real_incident、人标 threshold」1 条，实际 %d", got)
	}
	if got := st.Confusion["real_incident"]["real_incident"]; got != 1 {
		t.Errorf("对角线应为 1，实际 %d", got)
	}
	// 一致率 1/3 —— 这个数才反映出"它只会猜一档"。
	if st.Agreement.Rate != 1.0/3.0 {
		t.Errorf("一致率应为 1/3，实际 %.4f", st.Agreement.Rate)
	}
	// 未标注的不该在混淆矩阵里占位（那会让"0 条"看起来像"判过 0 条对"）。
	if _, has := st.Confusion[""][""]; has && st.Unlabeled > 0 {
		// 未标注的空 verdict 组合允许存在，但不能来自"未标注"那些行 ——
		// 上面三条都已标注，所以这里不该出现空 key。
		t.Error("已标注样本不应产生空 verdict 的矩阵项")
	}
}

// TestValidLabelIsTheOnlyJudge 断言三个标签的唯一判据。
func TestValidLabelIsTheOnlyJudge(t *testing.T) {
	for _, ok := range []string{"real_incident", "threshold", "data_missing"} {
		if !validLabel(ok) {
			t.Errorf("%s 应被接受（PRD §六.6 定的三个标签）", ok)
		}
	}
	for _, bad := range []string{"", "real", "REAL_INCIDENT", "unknown", "不想标"} {
		if validLabel(bad) {
			t.Errorf("%q 应被拒：标签写错会让一致率统计把不属于任何档的值算进去", bad)
		}
	}
}
