package retrieve

import (
	"context"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestSnippetFillAndRender 正文补充（`MNEMO_SNIPPET_EVENTS`）的三条不变量。
//
// 这条守的是 2026-12-06 的实测结论（bench-tuning §151）：`memory_search` 交给模型的
// "记忆"以前主要是**标题** + top-1 的**命中事件**，而答案常在同会话更近的事件里 ——
// 60 条英话题里事实可见率 0/60；换成"最近 2 条事件 × 每条 600 B"后 34/60（**现为默认**）。
// 所以：① 置 0 时必须一个字节都不变；② 打开后前几条命中要给正文、且优先于命中事件；
// ③ 笔记这类伪会话不许被补（它们自己就有正文，多查一次库纯属浪费）。
func TestSnippetFillAndRender(t *testing.T) {
	db := newDB(t)
	sid := "s-snip"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES (?, 'pi','pi','/tmp/p',1,'正文补充',5)`, sid); err != nil {
		t.Fatal(err)
	}
	add := func(ts int64, text string) {
		t.Helper()
		if _, err := db.InsertEvents([]store.EventRow{{SessionID: sid, TurnIdx: int(ts), TS: ts, Role: "assistant", Kind: "turn", Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	// 命中事件（老口径会把它当正文）+ 两条更近的事件（答案在这里）
	pad := "另外把这一轮跑过的几条命令按顺序记下来，方便下次直接照着复现，不用再从头想一遍当时到底做了些什么。"
	hitText := "沙箱构建脚本要改的地方比较多，先把现有的报错抄下来，再一条一条对着看，暂时还没有结论，等下一轮再说吧，这一轮只是把现场看清楚，不动代码。"
	near1 := "结论：沙箱构建失败是因为导出符号缺失，改 tools/sandbox.sh 就好。顺带把 sandbox 的默认超时从 60 提到 120 秒，实测不再误杀。" + pad
	near2 := "把上一条的结论复核了一遍，确认导出符号确实缺失，另一个候选原因是 PATH 里多了 homebrew 的 go，已排除；顺带把脚本里的 set -e 补上，免得下次又是一半失败一半成功还看不出是哪一步挂的。" + pad
	add(1, hitText)
	add(2, near1)
	add(3, near2)

	hits := []Hit{
		{SessionID: sid, Title: "正文补充", Event: EventHit{Text: hitText}},
		{SessionID: "note:7", Title: "一条笔记", Event: EventHit{Text: "笔记正文"}},
	}

	// ① 关掉时（`MNEMO_SNIPPET_EVENTS=0`）：不补、渲染与老行为一致
	t.Setenv("MNEMO_SNIPPET_EVENTS", "0")
	if got := RenderWith(ModeRecall, append([]Hit{}, hits...), Stats{}); strings.Contains(got.Text, "导出符号确实缺失") {
		t.Fatalf("关掉时不该出现会话里更近的事件正文:\n%s", got.Text)
	}
	r := New(db)
	r.fillSnippets(hits)
	if hits[0].Body != "" {
		t.Fatalf("关掉时不该填 Body: %q", hits[0].Body)
	}

	// ② 打开：补最近 1 条（取最新的那条事件），且渲染优先用 Snippet
	t.Setenv("MNEMO_SNIPPET_EVENTS", "1")
	t.Setenv("MNEMO_SNIPPET_BYTES", "200")
	hits[0].Body = ""
	r.fillSnippets(hits)
	if hits[0].Body == "" {
		t.Fatal("打开后第一条会话应补到正文")
	}
	if !strings.Contains(hits[0].Body, "PATH 里多了 homebrew") {
		t.Fatalf("应取**最近**那条散文事件: %q", hits[0].Body)
	}
	if len(hits[0].Body) > 200+8 { // 按字节裁（不劈多字节字符，可能少几个字节）
		t.Fatalf("正文没按字节上限裁: %d B", len(hits[0].Body))
	}
	// ③ 伪会话（笔记）不许被补，也不许发第二次查询
	if hits[1].Body != "" {
		t.Fatalf("笔记不该被补正文: %q", hits[1].Body)
	}

	out := RenderWith(ModeRecall, append([]Hit{}, hits...), Stats{})
	if !strings.Contains(out.Text, "homebrew") {
		t.Fatalf("渲染应优先用 Snippet:\n%s", out.Text)
	}
	if out.Bytes > BudgetFor(ModeRecall).MaxBytes {
		t.Fatalf("总字节越界：%d > %d", out.Bytes, BudgetFor(ModeRecall).MaxBytes)
	}
}

// TestSnippetDoesNotChangeRanking 正文补充只影响渲染，不许动排序/分数（否则评测口径会跟着变）。
func TestSnippetDoesNotChangeRanking(t *testing.T) {
	db := newDB(t)
	r := New(db)
	q := "沙箱里跑构建脚本总失败"

	t.Setenv("MNEMO_SNIPPET_EVENTS", "0")
	off, _, err := r.Recall(context.Background(), q, Options{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_SNIPPET_EVENTS", "2")
	r2 := New(db)
	on, _, err := r2.Recall(context.Background(), q, Options{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(off) != len(on) {
		t.Fatalf("条数变了：%d → %d", len(off), len(on))
	}
	for i := range off {
		if off[i].SessionID != on[i].SessionID || off[i].Score != on[i].Score {
			t.Fatalf("第 %d 条的会话/分数被正文补充改动了：%v/%v → %v/%v",
				i, off[i].SessionID, off[i].Score, on[i].SessionID, on[i].Score)
		}
	}
}
