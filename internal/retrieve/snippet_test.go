package retrieve

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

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
//
// 2026-12-06 审查指出：这条以前走的是裸 `Recall`（它**不补正文**），而且新库里没有命中，
// 于是循环一次都没跑、环境变量切换根本没穿透被测代码 —— 一条永远不可能失败的断言。
// 现在：造一个带散文事件的会话 → 两轮都走 `SearchWith`（填充发生在这里）→
// 先断言 on 轮**确实补到了正文**，再逐条比会话与分数。
func TestSnippetDoesNotChangeRanking(t *testing.T) {
	db := newDB(t)
	sid := "s-rank"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES (?, 'pi','pi','/tmp/p',1,'正文补充与排序',5)`, sid); err != nil {
		t.Fatal(err)
	}
	// 注意长度门槛：recentProse 的 SQL 里是 `length(text) >= 120`，而 SQLite 的 length()
	// 对 TEXT 数的是**字符**（不是字节）—— 中文短句容易差几个字，测试会静默变成空循环。
	prose := "结论：沙箱里跑构建脚本总失败，是因为 PATH 里的 go 版本不对；改成绝对路径调用后一次通过，" +
		"并且在 CI 上也复现过两轮。" +
		"顺带把 set -e 补上，免得下次又是一半失败一半成功还看不出是哪一步挂的，这一轮就先这样吧。" +
		"另外把超时从 60 秒提到 120 秒，实测不再误杀慢 CI。"
	for i, ts := range []int64{1, 2} {
		if _, err := db.InsertEvents([]store.EventRow{{SessionID: sid, TurnIdx: i, TS: ts, Role: "assistant", Kind: "turn", Text: prose}}); err != nil {
			t.Fatal(err)
		}
	}
	q := "沙箱里跑构建脚本总失败"

	t.Setenv("MNEMO_SNIPPET_EVENTS", "0")
	off, err := New(db).SearchWith(context.Background(), q, ModeRecall, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_SNIPPET_EVENTS", "2")
	on, err := New(db).SearchWith(context.Background(), q, ModeRecall, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(on.Hits) == 0 {
		t.Fatal("没有命中：这条测试又变成空循环了（生成器/分词变了？）")
	}
	filled := false
	for _, h := range on.Hits {
		if h.Body != "" {
			filled = true
		}
	}
	if !filled {
		t.Fatal("MNEMO_SNIPPET_EVENTS=2 时一条正文都没补：环境变量没穿透到填充路径，断言等于没跑")
	}
	if len(off.Hits) != len(on.Hits) {
		t.Fatalf("条数变了：%d → %d", len(off.Hits), len(on.Hits))
	}
	for i := range off.Hits {
		if off.Hits[i].SessionID != on.Hits[i].SessionID || off.Hits[i].Score != on.Hits[i].Score {
			t.Fatalf("第 %d 条的会话/分数被正文补充改动了：%v/%v → %v/%v",
				i, off.Hits[i].SessionID, off.Hits[i].Score, on.Hits[i].SessionID, on.Hits[i].Score)
		}
	}
}

// TestSnippetBytesClamp MNEMO_SNIPPET_BYTES 超过 SQL 侧上限时不能静默失效/漏非法 UTF-8。
//
// 2026-12-06 审查：原来 per 不钳（SQL 只取 snippetMaxBytes 字节），而 clipBytesLine 只在
// "超长"分支里修 UTF-8 —— per 调到 ≥ 实际长度后，被 substr 从中间切开的尾部会原样输出。
func TestSnippetBytesClamp(t *testing.T) {
	db := newDB(t)
	sid := "s-clamp"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES (?, 'pi','pi','/tmp/p',1,'超长正文',5)`, sid); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("结论：沙箱构建失败是因为导出符号缺失。", 200) // 足够长，必被 SQL 上限截断
	if _, err := db.InsertEvents([]store.EventRow{{SessionID: sid, TurnIdx: 1, TS: 1, Role: "assistant", Kind: "turn", Text: long}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_SNIPPET_EVENTS", "1")
	t.Setenv("MNEMO_SNIPPET_BYTES", "99999") // 远超 SQL 侧上限
	hits := []Hit{{SessionID: sid, Title: "超长正文"}}
	New(db).fillSnippets(hits)
	if hits[0].Body == "" {
		t.Fatal("应补到正文")
	}
	if n := len(hits[0].Body); n > snippetMaxBytes {
		t.Fatalf("正文 %d B 超过 SQL 侧上限 %d B（钳制失效）", n, snippetMaxBytes)
	}
	if !utf8.ValidString(hits[0].Body) {
		t.Fatal("正文尾部漏出了半个 UTF-8 字符")
	}
}
