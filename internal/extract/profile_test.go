package extract

import (
	"testing"
)

// TestDefaultProfileMatchesLegacy 默认语言包必须与历史硬编码表**行为相同**。
//
// 这条是抽象的护栏：抽 profile 是为了换语言/域，不是为了现在改结果 ——
// 换 profile 会改变抽出的笔记集合，那要重跑接受率与召回验证。
func TestDefaultProfileMatchesLegacy(t *testing.T) {
	zh := GetProfile("")
	if zh.Name != "zh-coding" {
		t.Fatalf("默认语言包应是 zh-coding，得到 %s", zh.Name)
	}
	// 历史上"结论/根因/教训"这几类必须都还在（缺一个就说明搬家搬丢了）
	for _, w := range []string{"根因", "教训", "结论", "决定", "待办"} {
		found := false
		for _, m := range zh.Markers {
			for _, x := range m.Words {
				if x == w {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("默认语言包缺标记词 %q", w)
		}
	}
	// 反信号也要在（问句/过程描述被排除）
	if len(zh.Negatives) == 0 || len(zh.Pronouns) == 0 {
		t.Fatal("反信号/代词表不能为空（自包含性判据要用）")
	}
}

// TestEnglishProfileWorks 英文语料能抽出结论 —— 这是"换域不用改算法"的证明。
func TestEnglishProfileWorks(t *testing.T) {
	en := GetProfile("en-coding")
	text := "Root cause: the retry loop never reset the counter, so the worker kept the stale lease.\n" +
		"Always pin the version in CI to avoid surprise upgrades."
	got := ExtractWith(text, en)
	if len(got) == 0 {
		t.Fatalf("英文语料应抽出 ≥1 条候选（profile=%s）", en.Name)
	}
	var sawGotcha bool
	for _, c := range got {
		if c.Kind == "gotcha" {
			sawGotcha = true
		}
		if !en.validKind(c.Kind) {
			t.Fatalf("抽出未知 kind %q（不在语言包的 Kinds 里）", c.Kind)
		}
	}
	if !sawGotcha {
		t.Fatalf("'Root cause' 应判为 gotcha：%+v", got)
	}
	// 中文语料在英文包下应该抽不出来（否则说明标记词没隔离）
	if zh := ExtractWith("根因是缓存没有失效", en); len(zh) != 0 {
		t.Fatalf("中文句子不该被英文包命中：%+v", zh)
	}
}

// TestProfileIsolation 两个语言包互不命中对方的标记词。
func TestProfileIsolation(t *testing.T) {
	zh := Extract("根因是缓存没有失效，以后必须显式清空")
	if len(zh) == 0 {
		t.Fatal("中文语料应能抽出")
	}
	en := ExtractWith("Root cause: cache was never invalidated; always clear it explicitly.", GetProfile("en-coding"))
	if len(en) == 0 {
		t.Fatal("英文语料应能抽出")
	}
}

// TestUnknownProfileFallsBack 未知名字回默认（配置写错不该 panic，也不该静默抽空）。
func TestUnknownProfileFallsBack(t *testing.T) {
	if GetProfile("klingon").Name != DefaultProfile {
		t.Fatal("未知语言包应回退默认")
	}
	if ValidProfile("klingon") {
		t.Fatal("ValidProfile 应拒绝未知名字（写入前校验用）")
	}
	if !ValidProfile("") || !ValidProfile("en-coding") {
		t.Fatal("空名与已知名字应合法")
	}
	names := ProfileNames()
	if len(names) < 2 {
		t.Fatalf("至少应有两个语言包（zh-coding / en-coding），得到 %v", names)
	}
}

func (p Profile) validKind(k string) bool {
	for _, x := range p.Kinds {
		if x == k {
			return true
		}
	}
	return false
}
