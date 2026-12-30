package store

import (
	"strings"
	"testing"
)

// 自动补引文：给"有来源会话但没引文"的老结论找回原话。
//
// 判据两条：① 覆盖率不够就**不给**（硬凑一句像相关的原话比没有更坏 —— 核验会通过，
// 但核的是错证据）；② 引文必须是**原文切片**（按 rune 切，多字节字符不能被劈开）。

func TestSuggestQuotesPicksSourcePassage(t *testing.T) {
	db, sid := quoteFixture(t) // 会话里有一条事件：「决定：构建一律走 tools/sandbox.sh，别直跑宿主」
	noteID, err := db.AddNote(Note{Project: "p", Kind: "decision", SourceSession: sid,
		Text: "构建一律走 tools/sandbox.sh，别直跑宿主"})
	if err != nil {
		t.Fatal(err)
	}
	// 另一条与任何事件都不像的结论：不许给它编引文
	badID, err := db.AddNote(Note{Project: "p", Kind: "decision", SourceSession: sid,
		Text: "这件事跟会话里的任何一句话都没有关系"})
	if err != nil {
		t.Fatal(err)
	}

	sugs, err := db.SuggestQuotes(50, 0.7)
	if err != nil {
		t.Fatal(err)
	}
	var got *QuoteSuggestion
	for i := range sugs {
		if sugs[i].NoteID == noteID {
			got = &sugs[i]
		}
		if sugs[i].NoteID == badID {
			t.Fatalf("不像任何事件的结论不该有引文建议：%+v", sugs[i])
		}
	}
	if got == nil {
		t.Fatalf("应给 #%d 找到来源原话：%+v", noteID, sugs)
	}
	if got.Coverage < 0.9 {
		t.Fatalf("覆盖率应接近 1：%.2f", got.Coverage)
	}
	// 引文必须是事件原文的一部分（不是拼接/生成的）
	if !strings.Contains(strings.Join(strings.Fields("决定：构建一律走 tools/sandbox.sh， 别直跑宿主"), " "),
		strings.Join(strings.Fields(got.Quote), " ")) && !strings.Contains(got.Quote, "构建一律走 tools/sandbox.sh") {
		t.Fatalf("引文应取自事件原文：%q", got.Quote)
	}
	// 核验能通过（这是补引文的意义）
	hit, _, err := db.NoteQuoteCheck(sid, got.Quote)
	if err != nil || !hit {
		t.Fatalf("补的引文应能在来源会话里逐字找到：hit=%v err=%v q=%q", hit, err, got.Quote)
	}
}

// TestQuoteWindowKeepsRunesIntact 切片不能劈开多字节字符（第一版按字节切，引文开头是乱码）。
func TestQuoteWindowKeepsRunesIntact(t *testing.T) {
	ev := strings.Repeat("前置内容。", 40) + "结论是：构建一律走沙箱。" + strings.Repeat("后置内容。", 40)
	q := quoteWindow(ev, "结论是：构建一律走沙箱")
	if strings.ContainsRune(q, '\uFFFD') {
		t.Fatalf("引文里有替换字符（多字节被劈开了）：%q", q)
	}
	if !strings.Contains(q, "构建一律走沙箱") {
		t.Fatalf("引文应把结论那句包住：%q", q)
	}
	if n := len([]rune(q)); n > NoteQuoteMaxRunes {
		t.Fatalf("引文超长：%d", n)
	}
}

// TestQuoteInTextBeyondFirst200 引文落在事件原文 200 字之后也必须匹配。
//
// 这是 2026-12-04 真库上踩到的坑：`QuoteInText` 两边都过 `QuoteTrim`，于是**事件原文也被截到
// 200 字**——落在后面的引文永远匹配不上。表现出来是"337 条补了引文、只有 14 条核验通过"，
// 而失败的那些看起来完全正常（引文确实在原文里，只是不在前 200 字）。
func TestQuoteInTextBeyondFirst200(t *testing.T) {
	pad := strings.Repeat("前置废话。", 80) // > 200 字
	text := pad + "真正的结论：构建一律走沙箱，别直跑宿主。"
	quote := "构建一律走沙箱，别直跑宿主"
	if !QuoteInText(quote, text) {
		t.Fatal("落在 200 字之后的引文应能匹配（文本侧不许截断）")
	}
	if QuoteInText("这句话不在原文里", text) {
		t.Fatal("不在原文里的不算命中")
	}
	// 存储侧仍然截断：引文超过 200 字会被裁
	long := QuoteTrim(strings.Repeat("字", 400))
	if n := len([]rune(long)); n != NoteQuoteMaxRunes {
		t.Fatalf("存储侧应截到 %d，实际 %d", NoteQuoteMaxRunes, n)
	}
}

// TestSuggestQuotesIncludesPending pending 也要补引文（2026-12-04）：人过 pending 时
// 最该看到的就是"这条是从哪句话抽出来的"。补引文不改状态，对没生效的笔记安全。
func TestSuggestQuotesIncludesPending(t *testing.T) {
	db, sid := quoteFixture(t)
	id, err := db.AddNote(Note{Project: "p", Kind: "decision", State: "pending", SourceSession: sid,
		Text: "构建一律走 tools/sandbox.sh，别直跑宿主"})
	if err != nil {
		t.Fatal(err)
	}
	sugs, err := db.SuggestQuotes(50, 0.7)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sugs {
		if s.NoteID == id {
			return
		}
	}
	t.Fatalf("pending 笔记 #%d 也该拿到引文建议：%+v", id, sugs)
}

// TestSuggestQuotesRejectsBadArgs limit < 1 / min 越界不再静默换成默认值（500 / 0.7）：
// CLI 打印的「下限 %.2f」必须就是实际过滤用的那个数，静默替换会让输出撒谎。
func TestSuggestQuotesRejectsBadArgs(t *testing.T) {
	db, _ := quoteFixture(t)
	for _, bad := range []int{0, -1} {
		if _, err := db.SuggestQuotes(bad, 0.7); err == nil || !strings.Contains(err.Error(), "limit 必须 >= 1") {
			t.Fatalf("SuggestQuotes(%d, 0.7) 应报 limit 越界，得到 %v", bad, err)
		}
	}
	for _, bad := range []float64{0, -0.5, 1.5, 2} {
		if _, err := db.SuggestQuotes(10, bad); err == nil || !strings.Contains(err.Error(), "min") {
			t.Fatalf("SuggestQuotes(10, %v) 应报 min 越界，得到 %v", bad, err)
		}
	}
	// 合法边界：min=1.0 允许（只给逐字相同的）
	if _, err := db.SuggestQuotes(10, 1.0); err != nil {
		t.Fatalf("min=1.0 是合法边界：%v", err)
	}
}

// TestSuggestQuotesFiltersBelowMin 覆盖率下限必须由 SuggestQuotes 自己过滤（两个输出分支共用一套口径）：
// 以前 CLI 的人类可读分支单独按 s.Coverage >= minCov 筛，--json 分支直接灌出去，
// 结果 `note quote --json --min 0.95` 照样吐出覆盖率 0.02 的引文。
func TestSuggestQuotesFiltersBelowMin(t *testing.T) {
	db, sid := quoteFixture(t) // 事件：「决定：构建一律走 tools/sandbox.sh，别直跑宿主」
	// 与事件只有一小截重叠：覆盖率落在 (0, 0.7) 之间，既非零也不够高
	text := "构建一律走 tools/sandbox.sh，另外还要补两段跟这句话完全无关的说明文字用来稀释覆盖率，再加一串与事件没有任何重合的字眼比如调度器和面板"
	if _, err := db.AddNote(Note{Project: "p", Kind: "decision", SourceSession: sid, Text: text}); err != nil {
		t.Fatal(err)
	}
	loose, err := db.SuggestQuotes(50, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	if len(loose) == 0 {
		t.Fatal("低限 0.01 下应能看到这条候选（覆盖率 > 0）")
	}
	cov := loose[0].Coverage
	if cov <= 0.01 || cov >= 0.7 {
		t.Fatalf("用例构造的覆盖率应落在 (0.01,0.7) 之间，实际 %.2f", cov)
	}
	// 下限刚好等于覆盖率：>= 保留
	at, err := db.SuggestQuotes(50, cov)
	if err != nil {
		t.Fatal(err)
	}
	if len(at) != 1 {
		t.Fatalf("下限 == 覆盖率(%.2f) 应保留，得到 %d 条", cov, len(at))
	}
	// 下限略高于覆盖率：必须过滤掉（JSON 与人类可读分支都拿到同一个结果）
	above, err := db.SuggestQuotes(50, cov+0.01)
	if err != nil {
		t.Fatal(err)
	}
	if len(above) != 0 {
		t.Fatalf("下限 %.2f 高于覆盖率 %.2f 时应一条都不给，得到 %+v", cov+0.01, cov, above)
	}
}
