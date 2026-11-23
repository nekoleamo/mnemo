package reflect

import (
	"context"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// seedCard 给会话写一张卡（digest 由零模型的 BuildCard 生成，这里手工给）。
func seedCard(t *testing.T, db *store.DB, sid, title, digest string) {
	t.Helper()
	if _, err := db.UpsertCard(store.Card{
		SessionID: sid, Project: "/tmp/demo", Title: title,
		Digest: digest, Keywords: "结论", TS: 1750000000000,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestSummaryUsesOnlyEvidenceText 摘要里的每个字都必须能在证据里找到原句（零幻觉）。
//
// 这条守的是 reflect 的立命之本：它不做生成。换句话说 ——
// 摘要句去掉引用与省略号后，必须是某条卡 digest / 某条笔记正文的子串。
func TestSummaryUsesOnlyEvidenceText(t *testing.T) {
	db := newDB(t)
	seedSession(t, db, "s1", "记忆系统重新梳理", "结论:检索服务两端退役卸载|文件:/tmp/a.go")
	seedCard(t, db, "s1", "记忆系统重新梳理",
		"结论:检索服务库已在 2026-11-03 两端退役卸载 ; 回滚要恢复备份 / 文件:a.go")
	if _, err := db.AddNote(store.Note{
		Project: "/tmp/demo", Kind: "fact", State: "accepted",
		Text:          "检索服务库退役：库内只有 1 个测试资源。",
		SourceSession: "s1",
	}); err != nil {
		t.Fatal(err)
	}

	res, err := Build(context.Background(), db, "为什么把 检索服务库退役了", Opt{K: 6, MaxBytes: 4000})
	if err != nil {
		t.Fatal(err)
	}
	if res.Summary == "" {
		t.Fatalf("有会话证据就该有摘要：%+v", res.Items)
	}
	c, err := db.CardBySessionID("s1")
	if err != nil {
		t.Fatal(err)
	}
	noteText := "检索服务库退役：库内只有 1 个测试资源。"
	for _, line := range strings.Split(strings.TrimSpace(res.Summary), "\n") {
		sent := strings.TrimPrefix(line, "- ")
		sent = stripRefTail(sent)
		if sent == "" {
			t.Fatalf("空摘要行：%q", line)
		}
		if !strings.Contains(c.Digest, sent) && !strings.Contains(noteText, sent) {
			t.Fatalf("摘要句不在证据里（疑似生成）：%q", sent)
		}
	}
}

// TestSummaryPrefersQueryOverlap 摘要按与查询的重合度挑，不按原顺序挑：
// 两条会话都有结论句时，含查询词的那条要排在前面。
func TestSummaryPrefersQueryOverlap(t *testing.T) {
	items := []Item{
		{Kind: "session", Ref: "[sess:aaaaaaaa]", Session: "a", Title: "清理下载缓存", Score: 9},
		{Kind: "session", Ref: "[sess:bbbbbbbb]", Session: "b", Title: "向量库选型", Score: 1},
	}
	cards := map[string]store.Card{
		"a": {Digest: "结论:清了 12 GB 的旧安装包"},
		"b": {Digest: "结论:embedding 用 0.6B，不用 4B"},
	}
	q := tokenSet(store.Bigrams(store.Normalize("4B embedding 为什么不用")))
	got := summarize(items, cards, q, 4000)
	if !strings.HasPrefix(got, "- embedding 用 0.6B") {
		t.Fatalf("应把含查询词的结论句排第一：\n%s", got)
	}
	// 闸门：一条真的沾边，另一条就该被丢掉（不是只排序）
	if strings.Contains(got, "清除") || strings.Contains(got, "旧安装包") {
		t.Fatalf("不沾边的结论句不该进摘要：\n%s", got)
	}
}

// TestSummaryFallsBackWithoutCards 没有卡的会话退回提纲里的「结论:」行，
// 不能因为 cards 缺失就整段摘要消失。
func TestSummaryFallsBackWithoutCards(t *testing.T) {
	items := []Item{{
		Kind: "session", Ref: "[sess:cccccccc]", Session: "c", Title: "旧会话",
		Text: " / 问过:为什么下线 / 结论:订阅到期后不再续费 / 文件:x.go",
	}}
	got := summarize(items, map[string]store.Card{}, map[string]struct{}{}, 4000)
	if !strings.Contains(got, "订阅到期后不再续费") {
		t.Fatalf("该退回提纲的结论行：%q", got)
	}
	if strings.Contains(got, "文件") && strings.Contains(got, "x.go") {
		t.Fatalf("摘要不该带文件段：%q", got)
	}
}

// TestSummaryRespectsBudget 摘要只拿预算的 1/4，且裁剪之后总字节仍不超。
func TestSummaryRespectsBudget(t *testing.T) {
	db := newDB(t)
	long := strings.Repeat("结论:这条结论很长，用来测试字节预算是否真的被遵守。", 20)
	seedSession(t, db, "s1", "长会话", long)
	seedCard(t, db, "s1", "长会话", strings.Repeat("结论:很长的卡片结论 ", 30))
	if _, err := db.AddNote(store.Note{
		Project: "/tmp/demo", Kind: "fact", State: "accepted",
		Text: "很长的一条笔记：" + strings.Repeat("细节", 200), SourceSession: "s1",
	}); err != nil {
		t.Fatal(err)
	}
	res, err := Build(context.Background(), db, "这条结论是什么", Opt{K: 5, MaxBytes: 400})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Summary) > 400/summaryDiv+8 {
		t.Fatalf("摘要超预算：%d", len(res.Summary))
	}
	if res.Bytes > 400 {
		t.Fatalf("总字节超预算：%d > 400", res.Bytes)
	}
}

// TestRenderShowsSummary 摘要渲染在最前面，并明说"没有生成"。
func TestRenderShowsSummary(t *testing.T) {
	res := &Result{
		Query:   "为什么这么定",
		Summary: "- 因为限流（[note:12]）\n",
		Items:   []Item{{Kind: "note", Ref: "[note:12]", Title: "结论 A", Text: "正文 A"}},
	}
	out := Render(res)
	i := strings.Index(out, "## 摘要")
	j := strings.Index(out, "## 结论（笔记")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("摘要该在证据前面：\n%s", out)
	}
	if !strings.Contains(out, "没有生成") {
		t.Fatalf("摘要段要标明抽取式：\n%s", out)
	}
}

// TestSummaryDropsUnrelatedLine 含有查询词的候选存在时，一个字都不沾的那条不能进摘要。
//
// 实测反例：问「检索服务 为什么下线」，第三条抽到引用链那个会话的
// 「已推到 NAS，远端 HEAD fd1da4b」—— 与问题无关却当了引子。
func TestSummaryDropsUnrelatedLine(t *testing.T) {
	items := []Item{
		{Kind: "note", Ref: "[note:1]", Text: "检索服务库退役，因为每轮多 7.4K token。", Score: 5},
		{Kind: "session", Ref: "[sess:aaaaaaaa]", Session: "a", Title: "推送", Score: 9},
	}
	cards := map[string]store.Card{"a": {Digest: "结论:已推到 NAS，工作区 0 项变更"}}
	q := tokenSet(store.Bigrams(store.Normalize("检索服务 为什么退役")))
	got := summarize(items, cards, q, 4000)
	if strings.Contains(got, "NAS") {
		t.Fatalf("不沾边的结论句不该进摘要：\n%s", got)
	}
	if !strings.Contains(got, "检索服务") {
		t.Fatalf("相关的结论句该在摘要里：\n%s", got)
	}
}

// TestSummaryNeedsMoreThanOneSharedBigram 只共享一个泛词（必须/什么）不算相关：
// 宁可不出摘要，也不给一句看起来像结论的废话。
func TestSummaryNeedsMoreThanOneSharedBigram(t *testing.T) {
	items := []Item{{Kind: "note", Ref: "[note:1]", Score: 9,
		Text: "沙箱里跑 pnpm build 会失败，构建必须走 tools/sandbox.sh。"}}
	q := tokenSet(store.Bigrams(store.Normalize("为什么 db prune 必须加 --yes")))
	if got := summarize(items, nil, q, 4000); got != "" {
		t.Fatalf("只共享「必须」不该出摘要：%q", got)
	}
}

// TestFirstSentence 中文句号后不带空格也要断句；英文的点要区分小数点与句末。
func TestFirstSentence(t *testing.T) {
	cases := []struct{ in, want string }{
		{"## 标题\n正文第一句。第二句", "正文第一句。"},
		{"- 结论：默认 0.6B。回滚", "结论：默认 0.6B。"},
		{"version 1.2 is fine. more text", "version 1.2 is fine."},
		{"只有一句没有标点", "只有一句没有标点"},
	}
	for _, c := range cases {
		if got := firstSentence(c.in); got != c.want {
			t.Fatalf("firstSentence(%q) = %q，应为 %q", c.in, got, c.want)
		}
	}
}

// stripRefTail 去掉行尾的「（[note:12]）」引用与省略号。
func stripRefTail(s string) string {
	if i := strings.LastIndex(s, "（["); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSuffix(strings.TrimSpace(s), "…")
}
