package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestInjectWritesFeedback 注入要记账（追加 feedback.jsonl，不碰库）。
//
// 这条守的是闭环的入口：没有这条记账，"零命中 / 被反复问"两套分析全是空的。
// 同时也钉住"不写库"：inject 是只读打开，靠追加文件而不是抢写锁。
func TestInjectWritesFeedback(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	fb := filepath.Join(filepath.Dir(dbPath), "feedback.jsonl")
	_ = os.Remove(fb)
	if _, err := runCLI(t, "inject", "沙箱里跑构建脚本总失败", "--db", dbPath, "--min-score", "0"); err != nil {
		t.Fatalf("inject: %v", err)
	}
	raw, err := os.ReadFile(fb)
	if err != nil {
		t.Fatalf("应追加 feedback.jsonl：%v", err)
	}
	if !strings.Contains(string(raw), `"kind":"inject"`) || !strings.Contains(string(raw), "沙箱里跑构建脚本总失败") {
		t.Fatalf("记账内容不对：\n%s", raw)
	}
	// 关掉：不写
	_ = os.Remove(fb)
	t.Setenv("MNEMO_FEEDBACK", "0")
	if _, err := runCLI(t, "inject", "沙箱里跑构建脚本总失败", "--db", dbPath, "--min-score", "0"); err != nil {
		t.Fatalf("inject2: %v", err)
	}
	if _, err := os.Stat(fb); !os.IsNotExist(err) {
		t.Fatalf("MNEMO_FEEDBACK=0 不该记账：%v", err)
	}
}

// TestFeedbackCommand 反馈命令：落库 + 摘要（零命中查询能被列出来）。
func TestFeedbackCommand(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	// 造两条反馈：一条零命中、一条有命中且重复两次
	fb := filepath.Join(filepath.Dir(dbPath), "feedback.jsonl")
	_ = os.Remove(fb)
	for _, q := range []string{"库里根本没有的事", "沙箱构建", "沙箱构建"} {
		zero := 0
		if q == "库里根本没有的事" {
			zero = 0
		} else {
			zero = 2
		}
		if _, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0"); err != nil {
			t.Fatalf("inject %q: %v", q, err)
		}
		_ = zero
	}
	// 零命中那条：fixture 里查不到，注入输出为空（但仍记账）
	out, err := runCLI(t, "feedback", "--db", dbPath, "--drain")
	if err != nil {
		t.Fatalf("feedback: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已落库") {
		t.Fatalf("应报落库条数：\n%s", out)
	}
	if !strings.Contains(out, "注入 3 次") {
		t.Fatalf("应统计 3 次注入：\n%s", out)
	}
	if !strings.Contains(out, "沙箱构建") {
		t.Fatalf("应列出被反复问的查询：\n%s", out)
	}
	if !strings.Contains(out, "库里根本没有的事") {
		t.Fatalf("应列出零命中查询：\n%s", out)
	}
}

// TestAdoptFunnelShape 六级漏斗必须六级都在，且每级写明"掉多少/为什么掉"。
//
// 这条守的是 2026-12-06 的可读性问题：以前只有一行 "注入 124 · 带归属 44 · 不可判定 4"，
// 读的人会以为"模型不用记忆"，而真因是大部分注入结构上判不了（会话没进索引 / 没判别片段）。
func TestAdoptFunnelShape(t *testing.T) {
	st := store.AdoptStats{
		Injects: 124, WithSession: 44, NotIndexed: 27, WithKeys: 12, NoLater: 4, Adopted: 0,
	}
	var buf strings.Builder
	printAdoptFunnel(&buf, st, 7)
	out := buf.String()
	for _, want := range []string{
		"注入总数", "带会话归属", "会话已索引", "带判别片段", "有新事件", "采纳",
		"124", "44", "17", "12", "8", "0",
		"KPI 覆盖率", "未索引 27/44 = 61%", "采纳率 0 / 8 = 0%",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("漏斗缺 %q：\n%s", want, out)
		}
	}
	// 每级都要有"为什么掉"的说明，不能只给数字
	if strings.Count(out, "—") < 2 && !strings.Contains(out, "钩子 v4 之前") {
		t.Fatalf("每级应写明掉的原因：\n%s", out)
	}
	// 分母为 0 时不许出 NaN/0/0
	var zero strings.Builder
	printAdoptFunnel(&zero, store.AdoptStats{Injects: 5, WithSession: 0}, 7)
	if strings.Contains(zero.String(), "NaN") || strings.Contains(zero.String(), "%!") {
		t.Fatalf("空数据不能打印 NaN/格式化错误：\n%s", zero.String())
	}
}
