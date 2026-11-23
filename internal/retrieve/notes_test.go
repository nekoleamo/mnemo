package retrieve

import (
	"context"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// addNote 往测试库里写一条笔记。
func addNote(t *testing.T, db *store.DB, n store.Note) int64 {
	t.Helper()
	if n.Kind == "" {
		n.Kind = "fact"
	}
	id, err := db.AddNote(n)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestNoteLaneRecall 笔记路的基本形态：查询命中笔记 → 结果里出现 `note:<id>` 伪会话，
// lane 记成 note，标题取笔记首句，代表"事件"就是笔记正文。
func TestNoteLaneRecall(t *testing.T) {
	db := newDB(t)
	id := addNote(t, db, store.Note{
		Project: "mnemo", Kind: "gotcha",
		Text: "沙箱里跑 pnpm build 必失败。改用 tools/sandbox.sh 加 go build。",
	})
	r := New(db)
	res, err := r.SearchWith(context.Background(), "沙箱里构建脚本跑不起来", ModeContext, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 {
		t.Fatal("笔记没被召回")
	}
	var h Hit
	ok := false
	for _, x := range res.Hits {
		if x.SessionID == NoteSessionID(id) {
			h, ok = x, true
		}
	}
	if !ok {
		t.Fatalf("笔记没进结果: %+v", res.Hits)
	}
	if h.Score <= 0 {
		t.Fatalf("笔记没有得分: %+v", h)
	}
	if h.Title != "沙箱里跑 pnpm build 必失败" {
		t.Fatalf("标题应取首句: %q", h.Title)
	}
	if h.Project != "mnemo" || h.Event.Kind != "note" {
		t.Fatalf("渲染字段不对: %+v", h)
	}
	if !strings.Contains(strings.Join(h.Lanes, ","), "note") {
		t.Fatalf("lane 没记成 note: %v", h.Lanes)
	}
	if res.Stats.Cands["note"] != 1 {
		t.Fatalf("候选统计不对: %+v", res.Stats.Cands)
	}
	// 事件语料里也有"沙箱"（seed 的 s0/s1），所以结果里应当两边都在
	var hasSession bool
	for _, x := range res.Hits {
		if x.SessionID == "s0" || x.SessionID == "s1" {
			hasSession = true
		}
	}
	if !hasSession {
		t.Fatalf("事件命中被笔记挤掉了: %+v", res.Hits)
	}
}

// TestNoteLaneDisabled MNEMO_PRIOR_NOTE=0 时整条路关掉（老库/不想用笔记的人）。
func TestNoteLaneDisabled(t *testing.T) {
	db := newDB(t)
	addNote(t, db, store.Note{Project: "mnemo", Text: "沙箱里跑 pnpm build 必失败"})
	t.Setenv("MNEMO_PRIOR_NOTE", "0")
	res, err := New(db).SearchWith(context.Background(), "沙箱里构建脚本跑不起来", ModeContext, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Hits {
		if noteID(h.SessionID) != 0 {
			t.Fatalf("关了笔记路却召回了 %s", h.SessionID)
		}
	}
}

// TestNoteLaneStateFilter superseded / rejected 的笔记不能被召回：
// 召回一条"已被取代的结论"比不召回更糟（模型会照着过时结论做事）。
func TestNoteLaneStateFilter(t *testing.T) {
	db := newDB(t)
	if _, err := db.AddNote(store.Note{Project: "mnemo", State: "superseded", Text: "沙箱里跑 pnpm build 必失败"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{Project: "mnemo", State: "rejected", Text: "沙箱里跑 pnpm build 也能过"}); err != nil {
		t.Fatal(err)
	}
	// superseded_by 指向另一条笔记的也要挡掉
	old := addNote(t, db, store.Note{Project: "mnemo", Text: "沙箱里跑 pnpm build 用 --force 能过"})
	if _, err := db.W().Exec(`UPDATE notes SET superseded_by = 1 WHERE id = ?1`, old); err != nil {
		t.Fatal(err)
	}
	res, err := New(db).SearchWith(context.Background(), "沙箱里构建脚本跑不起来", ModeContext, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Hits {
		if noteID(h.SessionID) != 0 {
			t.Fatalf("过时/被取代的笔记仍被召回: %s %q", h.SessionID, h.Title)
		}
	}
}

// TestNoteLaneWeight 权重就是"能不能进结果"的开关：与事件路同量纲（1/(k+rank)），
// 所以 w 越小越靠后 —— 这也是扫参的基础（默认 0.6，退化就往下调）。
func TestNoteLaneWeight(t *testing.T) {
	db := newDB(t)
	addNote(t, db, store.Note{Project: "mnemo", Text: "沙箱里跑 pnpm build 必失败"})
	q := "沙箱里构建脚本跑不起来"

	t.Setenv("MNEMO_PRIOR_NOTE", "0.6")
	low := recallNow(t, db, q)
	t.Setenv("MNEMO_PRIOR_NOTE", "3")
	high := recallNow(t, db, q)
	rank := func(hits []Hit) int {
		for i, h := range hits {
			if noteID(h.SessionID) != 0 {
				return i
			}
		}
		return -1
	}
	rl, rh := rank(low), rank(high)
	if rl < 0 || rh < 0 {
		t.Fatalf("笔记没进结果: low=%d high=%d", rl, rh)
	}
	if rh > rl {
		t.Fatalf("权重调高后排得更靠后: 0.6→#%d, 3→#%d", rl+1, rh+1)
	}
}

// recallNow 测试辅助：默认限额跑一次召回。
func recallNow(t *testing.T, db *store.DB, q string) []Hit {
	t.Helper()
	hits, _, err := New(db).Recall(context.Background(), q, Options{Limit: 8, Snippet: 200})
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

// TestNoteSessionIDRoundTrip 伪会话 ID 的编解码（hydrate 靠它分流笔记与真实会话）。
func TestNoteSessionIDRoundTrip(t *testing.T) {
	if got := NoteSessionID(42); got != "note:42" {
		t.Fatalf("NoteSessionID = %q", got)
	}
	if got := noteID("note:42"); got != 42 {
		t.Fatalf("noteID = %d", got)
	}
	for _, bad := range []string{"01abc", "note:", "note:x", ""} {
		if got := noteID(bad); got != 0 {
			t.Fatalf("noteID(%q) = %d, 期望 0", bad, got)
		}
	}
}

// TestNoteLaneOlderSchema 没有 notes_cjk 的老库（v9 之前）不能让整次召回失败：
// 笔记路是增强通道，表不存在就当没这一路。
func TestNoteLaneOlderSchema(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`DROP TABLE notes_cjk`); err != nil {
		t.Fatal(err)
	}
	hits, _, err := New(db).Recall(context.Background(), "沙箱里构建脚本跑不起来", Options{Limit: 5, Snippet: 80})
	if err != nil {
		t.Fatalf("缺 notes_cjk 不该整体失败: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("事件路应该照常召回")
	}
}

// TestNoteProjectPreferred 项目偏向：同项目笔记保持原分，其它项目降权但**不隐藏**；
// 库里没有这个项目名时干脆不降权（拿猜错的项目名压低所有笔记等于随机藏东西）。
func TestNoteProjectPreferred(t *testing.T) {
	db := newDB(t)
	mine := addNote(t, db, store.Note{Project: "mnemo", Text: "沙箱里跑 pnpm build 必失败"})
	other := addNote(t, db, store.Note{Project: "pi", Text: "沙箱里跑 pnpm build 会卡住"})
	q := "沙箱里跑 pnpm build"

	rank := func(project string) (mineRank, otherRank int) {
		t.Helper()
		hits, _, err := New(db).Recall(context.Background(), q, Options{Limit: 8, Snippet: 200, Project: project})
		if err != nil {
			t.Fatal(err)
		}
		mineRank, otherRank = -1, -1
		for i, h := range hits {
			switch h.SessionID {
			case NoteSessionID(mine):
				mineRank = i
			case NoteSessionID(other):
				otherRank = i
			}
		}
		return
	}

	// 同项目排在别的项目前面
	if m, o := rank("mnemo"); m < 0 || o < 0 || m > o {
		t.Fatalf("同项目笔记应排在前面: mnemo #%d, pi #%d", m+1, o+1)
	}
	// 换成 pi 视角，顺序反过来（说明是偏向而不是写死）
	if m, o := rank("pi"); m < 0 || o < 0 || o > m {
		t.Fatalf("换成 pi 视角后顺序应反转: mnemo #%d, pi #%d", m+1, o+1)
	}
	// 库里不存在的项目名：不做降权（两条都在，且分数相等 → 按 id 稳定）
	if m, o := rank("不存在的项目"); m < 0 || o < 0 {
		t.Fatalf("猜错项目名不该把笔记藏掉: mnemo #%d, pi #%d", m+1, o+1)
	}
	// 关掉降权：两条得分相同
	t.Setenv("MNEMO_NOTE_OFFPROJECT", "1")
	hits, _, err := New(db).Recall(context.Background(), q, Options{Limit: 8, Snippet: 200, Project: "mnemo"})
	if err != nil {
		t.Fatal(err)
	}
	var sm, so float64
	for _, h := range hits {
		if h.SessionID == NoteSessionID(mine) {
			sm = h.Score
		}
		if h.SessionID == NoteSessionID(other) {
			so = h.Score
		}
	}
	if sm != so {
		t.Fatalf("off=1 时两条笔记应同分: %f vs %f", sm, so)
	}
}

// TestImportanceKnobOffByDefault importance 默认**不进**排序（只做同分 tie-break）。
//
// 为什么钉：importance 是零模型规则算出来的主观标签，没被评测集证明过；
// 一旦默认乘进分数，等于拿主观换客观。开关只在显式给 MNEMO_PRIOR_IMPORTANCE 时才生效。
func TestImportanceKnobOffByDefault(t *testing.T) {
	db := newDB(t)
	// 两条内容一样的笔记，importance 一个高一个低
	hi, err := db.AddNote(store.Note{Project: "/tmp/p", Kind: "decision", Text: "沙箱构建走 go build",
		SourceSession: "s0"})
	if err != nil {
		t.Fatal(err)
	}
	lo, err := db.AddNote(store.Note{Project: "/tmp/p", Kind: "todo", Text: "沙箱构建走 go build",
		SourceSession: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE notes SET importance = 0.9 WHERE id = ?1`, hi); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE notes SET importance = 0.1 WHERE id = ?1`, lo); err != nil {
		t.Fatal(err)
	}
	scoreOf := func(env string) (float64, float64) {
		if env == "" {
			t.Setenv("MNEMO_PRIOR_IMPORTANCE", "")
		} else {
			t.Setenv("MNEMO_PRIOR_IMPORTANCE", env)
		}
		r := New(db)
		hits, _, err := r.Recall(context.Background(), "沙箱里跑构建脚本总失败该怎么改", Options{Limit: 8, Snippet: 40})
		if err != nil {
			t.Fatal(err)
		}
		var a, b float64
		for _, h := range hits {
			if h.SessionID == NoteSessionID(hi) {
				a = h.Score
			}
			if h.SessionID == NoteSessionID(lo) {
				b = h.Score
			}
		}
		return a, b
	}
	h0, l0 := scoreOf("")
	if h0 <= 0 || l0 <= 0 {
		t.Fatalf("前置：两条笔记都该进结果：hi=%.4f lo=%.4f", h0, l0)
	}
	if diff := h0 - l0; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("默认（0）时 importance 不该影响分数：hi=%.4f lo=%.4f", h0, l0)
	}
	h1, l1 := scoreOf("1")
	// w=1 时分数按 importance 缩放（不是"高的一定涨"）：重要的是**差距被拉开**
	if l1 >= h1 || h1 < 3*l1 {
		t.Fatalf("w=1 时应按 importance 拉开差距：hi %.4f→%.4f lo %.4f→%.4f", h0, h1, l0, l1)
	}
}
