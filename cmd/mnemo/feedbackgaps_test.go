package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// gapsDraftDB 一个空库（草稿只写 notes，不依赖语料）。
func gapsDraftDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestDraftGapsThreeBuckets 零命中按重放判定归三档，一档一块写进同一张 pending 草稿。
//
// 为什么要钉（2026-12-07，E 的收尾）：两档（lex/new）时人还得自己判断"到底是我说法不对、
// 还是库里真没有、还是闸门没给"；重放已经把原因分开，周任务只负责摆整齐。
func TestDraftGapsThreeBuckets(t *testing.T) {
	db := gapsDraftDB(t)
	items := []GapItem{
		{Query: "换说法那题", Times: 3, Project: "mnemo", Verdict: "rephrase"},
		{Query: "库里没有那题", Times: 1, Project: "mnemo", Verdict: "missing"},
		{Query: "闸门吃掉那题", Times: 2, Project: "mnemo", Verdict: "gate"},
		{Query: "现在已经有了那题", Times: 1, Project: "mnemo", Verdict: "grew"},
	}
	var out bytes.Buffer
	if err := draftGaps(db, items, 7, 5, &out); err != nil {
		t.Fatal(err)
	}
	var text string
	if err := db.R().QueryRow(`SELECT text FROM notes WHERE kind='todo' ORDER BY id DESC LIMIT 1`).Scan(&text); err != nil {
		t.Fatalf("应写出一张草稿：%v", err)
	}
	for _, want := range []string{"该换说法", "换说法那题", "该补语料", "库里没有那题", "机制侧", "闸门吃掉那题"} {
		if !strings.Contains(text, want) {
			t.Fatalf("草稿里缺 %q：\n%s", want, text)
		}
	}
	// grew = 数据长出来了，不是语料问题，但也不该被藏起来（归在机制侧）
	if !strings.Contains(text, "现在已经有了那题") {
		t.Fatalf("grew 也该进机制侧（观察项），实际：\n%s", text)
	}
}

// TestDraftGapsDedupesByKey 同一批要点反复跑只写一张草稿。
//
// 两个坑各钉一次：① AddNote 会掐掉正文尾部换行，拿全文逐字比永远不中；
// ② 周任务每周跑，`×次数` 每周都在变，逐字比等于每周长一张新待办 —— 待办被同一个东西
// 填满之后人就不看了。所以键取"各档列出的那几条查询"，计数变化不影响。
func TestDraftGapsDedupesByKey(t *testing.T) {
	db := gapsDraftDB(t)
	base := []GapItem{
		{Query: "A 题", Times: 1, Project: "p", Verdict: "rephrase"},
		{Query: "B 题", Times: 1, Project: "p", Verdict: "missing"},
	}
	var out bytes.Buffer
	if err := draftGaps(db, base, 7, 5, &out); err != nil {
		t.Fatal(err)
	}
	// 次数变了：要点没变，不该重写
	bumped := []GapItem{
		{Query: "A 题", Times: 9, Project: "p", Verdict: "rephrase"},
		{Query: "B 题", Times: 4, Project: "p", Verdict: "missing"},
	}
	out.Reset()
	if err := draftGaps(db, bumped, 7, 5, &out); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE kind='todo'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("要点没变却写了 %d 张草稿（应复用第一张）", n)
	}
	if !strings.Contains(out.String(), "已有一张同样的草稿") {
		t.Fatalf("重复时应说明原因，实际输出：%s", out.String())
	}
	// 换一条新题（要点变了）→ 应该再写一张
	out.Reset()
	fresh := append(append([]GapItem{}, base...), GapItem{Query: "C 题", Times: 1, Project: "p", Verdict: "missing"})
	if err := draftGaps(db, fresh, 7, 2, &out); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE kind='todo'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("要点变了应再写一张，实际 %d 张", n)
	}
}

// TestZeroHitGapsEntranceBuckets entrance=active/inject/all 三种口径：all 不含 inject_skip，
// 且各自 otherN 计数正确。
func TestZeroHitGapsEntranceBuckets(t *testing.T) {
	db := gapsDraftDB(t)
	now := store.NowMS()
	ins := func(mode, q string) {
		if _, err := db.W().Exec(`INSERT INTO query_log(ts, mode, q, result_n, bytes, latency_ms, picked_ids) VALUES(?,?,?,?,0,1,'')`,
			now, mode, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	ins("recall", "主动查询一")
	ins("inject", "注入空块一")
	ins("inject_skip", "被拦下的注入")
	cases := []struct {
		entrance string
		items    int
		other    int
	}{
		{"active", 1, 1},
		{"inject", 1, 1},
		{"all", 2, 1},
	}
	for _, c := range cases {
		items, _, other, err := zeroHitGaps(db, 14, 20, 1, "", false, c.entrance)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != c.items || other != c.other {
			t.Fatalf("entrance=%s: items=%d other=%d（期望 %d/%d）", c.entrance, len(items), other, c.items, c.other)
		}
	}
	items, _, _, err := zeroHitGaps(db, 14, 20, 1, "", false, "all")
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Query == "被拦下的注入" {
			t.Fatal("entrance=all 不应把 inject_skip 列进零命中清单")
		}
	}
}
