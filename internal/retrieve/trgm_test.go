package retrieve

import (
	"context"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 这一组守的是子串路换形态之后的两件事（docs/bench-tuning.md §66.2）：
//  1. 查询串必须**正确**：索引从 detail=full 换成 detail=column（不存位置），短语查询会直接报错，
//     所以改成"三元组 AND + instr 逐字校验"；
//  2. 结果必须**等价**：三元组 AND 只是"都出现过"的超集，真正判子是 instr。

func TestTrigramTokens(t *testing.T) {
	if got := strings.Join(trigramTokens("abcdef"), ","); got != "abc,bcd,cde,def" {
		t.Fatalf("三元组窗口不对：%s", got)
	}
	// 中文按 rune 切（FTS5 的 trigram 分词器也按字符）
	if got := strings.Join(trigramTokens("记忆系统"), ","); got != "记忆系,忆系统" {
		t.Fatalf("中文三元组不对：%s", got)
	}
	// 少于 3 个字符没有三元组（trigram 索引里本来就没有它）
	if toks := trigramTokens("ab"); toks != nil {
		t.Fatalf("两个字符不该有三元组：%v", toks)
	}
}

func TestTrgmAndQuery(t *testing.T) {
	match, exact := trgmAndQuery("sandbox.sh", false)
	if len(exact) != 1 || exact[0] != "sandbox.sh" {
		t.Fatalf("exact 应是原始词：%v", exact)
	}
	// 长词按预算抽（默认 6 个，首尾必取）—— 抽得少但仍是超集，精确性由 instr 兜底
	if n := strings.Count(match, `"`); n != 2*trigramAndMax {
		t.Fatalf("应抽 %d 个三元组，实际 %d：%s", trigramAndMax, n/2, match)
	}
	if !strings.HasPrefix(match, `"san"`) || !strings.HasSuffix(match, `".sh"`) {
		t.Fatalf("首尾三元组必须保留：%s", match)
	}
	// 抽的是均匀分布的三元组（首/中/尾都覆盖），不是"前 6 个"
	for _, tok := range []string{`"san"`, `"box"`, `".sh"`} {
		if !strings.Contains(match, tok) {
			t.Fatalf("match 缺 %s：%s", tok, match)
		}
	}

	// OR 轮：词间 OR，exact 保留每个词（instr 用 OR 链校验）
	match, exact = trgmAndQuery("sandbox runner", true)
	if len(exact) != 2 || !strings.Contains(match, " OR ") {
		t.Fatalf("OR 轮应有 2 个词且用 OR 连接：%v / %s", exact, match)
	}
	// 多词查询：三元组预算按词均分（每词下限 3），否则交集数翻倍而候选没少多少
	match, exact = trgmAndQuery("sandbox.sh another-long-identifier", false)
	if len(exact) != 2 {
		t.Fatalf("两个词都应进 exact：%v", exact)
	}
	for _, part := range strings.Split(match, `" "`) {
		_ = part
	}
	if n := strings.Count(match, `"`); n > 2*2*3 {
		t.Fatalf("多词查询每词最多 3 个三元组（总预算 6 均分），实际 %d 个：%s", n/2, match)
	}

	// 短词被跳过（trigram 覆盖不到），也不进 exact
	if match, exact = trgmAndQuery("ab cd", false); match != "" || exact != nil {
		t.Fatalf("全是短词应返回空：%q %v", match, exact)
	}
}

func TestInstrChain(t *testing.T) {
	if got := instrChain(0, false, "e.text_norm"); got != "1 = 1" {
		t.Fatalf("空链应是恒真：%s", got)
	}
	got := instrChain(2, false, "e.text_norm")
	if got != "(instr(e.text_norm, ?4) > 0 AND instr(e.text_norm, ?5) > 0)" {
		t.Fatalf("AND 链不对：%s", got)
	}
	if got := instrChain(2, true, "e.text_norm"); !strings.Contains(got, " OR ") {
		t.Fatalf("OR 链不对：%s", got)
	}
	// SQL 骨架：必须绑 4 个参数（match/limit/excludeSince/exact…），且 LIMIT 在 ?2
	sql := trgmCandidateSQL(3, false)
	for _, want := range []string{"MATCH ?1", "LIMIT ?2", "?3 = 0", "instr(e.text_norm, ?6) > 0"} {
		if !strings.Contains(sql, want) {
			t.Fatalf("SQL 缺 %q：\n%s", want, sql)
		}
	}
}

// TestTrgmLaneExactMatch 子串路必须**逐字**命中：三元组都在但不相邻的不算。
//
// 这条是换 detail=column 的代价守卫 —— 没有 instr 校验时，"abc…bcd…cde" 这种散落文本
// 会命中 "abcde"，属于典型的假阳性。
func TestTrgmLaneExactMatch(t *testing.T) {
	db := newDB(t)
	// 造一条"三元组都有、但不是子串"的事件
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s9','pi','pi','/tmp/p',1,'散落三元组',1)`); err != nil {
		t.Fatal(err)
	}
	scattered := "aaa bbb ccc ddd eee" // "abcde" 的三元组 abc/bcd/cde 都不存在，用它不成立
	_ = scattered
	if _, err := db.InsertEvents([]store.EventRow{{
		SessionID: "s9", TurnIdx: 1, TS: 9, Role: "assistant", Kind: "turn",
		// ⚠ 正文里不能出现 "abcde" 本身（第一版写了，测试就自己把答案放了进去）
		Text: "abcXYbcdXYcde 分布着三个三元组，但没有连续的五字符组合",
	}}); err != nil {
		t.Fatal(err)
	}

	r := New(db)
	hits, st, err := r.Recall(context.Background(), "abcde", Options{Limit: 5, Snippet: 20})
	if err != nil {
		t.Fatalf("召回失败（子串路 SQL 出错？）: %v", err)
	}
	for _, h := range hits {
		if h.SessionID == "s9" {
			t.Fatalf("散落三元组不该命中：cands=%v", st.Cands)
		}
	}

	// 真子串必须命中（同一条路）
	if _, err := db.InsertEvents([]store.EventRow{{
		SessionID: "s1", TurnIdx: 2, TS: 10, Role: "assistant", Kind: "turn",
		Text: "这里真的出现了 abcde 这个子串",
	}}); err != nil {
		t.Fatal(err)
	}
	hits, _, err = r.Recall(context.Background(), "abcde", Options{Limit: 5, Snippet: 20})
	if err != nil {
		t.Fatal(err)
	}
	var ok bool
	for _, h := range hits {
		if h.SessionID == "s1" {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("真子串应命中 s1：%v", hits)
	}
}

// TestTrgmLaneSurvivesNoExclude AND 轮（不带 excludeSince）也要能跑 —— 两条分支的参数个数不同，
// 这是最容易写错的地方（多绑/少绑一个参数在 SQLite 里是运行时报错，不是编译期）。
func TestTrgmLaneSurvivesNoExclude(t *testing.T) {
	db := newDB(t)
	r := New(db)
	for _, opt := range []Options{
		{Limit: 5, Snippet: 20},                  // excludeSince = 0
		{Limit: 5, Snippet: 20, ExcludeSince: 2}, // 带时间过滤
	} {
		if _, _, err := r.Recall(context.Background(), "sandbox.sh", opt); err != nil {
			t.Fatalf("子串路报错（参数绑定不对？）opt=%+v: %v", opt, err)
		}
	}
}
