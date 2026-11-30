package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// v15：声明边（关系当一等公民）—— 写路径的契约都在这一个文件里守着。

func declTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mkNote(t *testing.T, db *DB, text string) int64 {
	t.Helper()
	id, err := db.AddNote(Note{Project: "p", Kind: "decision", Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// 没有证据的声明一律拒收 —— 这是"写时声明"唯一能守住精度的理由。
func TestDeclareNoteRelRequiresEvidence(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "构建走 pnpm")
	b := mkNote(t, db, "构建别用 pnpm，改用 bun")
	if _, err := db.DeclareNoteRel(NoteRel{Src: a, Dst: b, Kind: "related"}); err == nil {
		t.Fatal("缺证据应该报错")
	}
	if _, err := db.DeclareNoteRel(NoteRel{Src: a, Dst: b, Kind: "related", Evidence: "  "}); err == nil {
		t.Fatal("空白证据应该报错")
	}
	rels, err := db.NoteRels(a)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 0 {
		t.Fatalf("拒收后不该留下边：%+v", rels)
	}
}

func TestDeclareNoteRelRejectsBadInput(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "构建走 pnpm")
	cases := []NoteRel{
		{Src: a, Dst: a, Kind: "related", Evidence: "自己"},          // 自指
		{Src: a, Dst: 99999, Kind: "related", Evidence: "不存在"},     // 悬空
		{Src: a, Dst: 99998, Kind: "duplicates", Evidence: "派生类型"}, // 不在闭集
	}
	for i, c := range cases {
		if _, err := db.DeclareNoteRel(c); err == nil {
			t.Fatalf("用例 %d 应该报错：%+v", i, c)
		}
	}
}

func TestDeclareNoteRelWritesAndReadsBack(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "构建走 pnpm")
	b := mkNote(t, db, "构建别用 pnpm，改用 bun")
	created, err := db.DeclareNoteRel(NoteRel{Src: a, Dst: b, Kind: "depends_on",
		Evidence: "note:12 说默认关", Why: "档位闸顺序"})
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("第一次声明应该算新建")
	}
	if created, err = db.DeclareNoteRel(NoteRel{Src: a, Dst: b, Kind: "depends_on",
		Evidence: "note:12 说默认关，这次实测开了掉 hit@1"}); err != nil || created {
		t.Fatalf("重复声明应该是覆盖（created=false）：%v created=%v", err, created)
	}

	// 双向都能看见
	for _, id := range []int64{a, b} {
		rels, err := db.NoteRels(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(rels) != 1 || rels[0].Kind != "depends_on" || rels[0].Origin != "declared" {
			t.Fatalf("#%d 应该看见这条声明边：%+v", id, rels)
		}
		if !strings.Contains(rels[0].Evidence, "hit@1") {
			t.Fatalf("证据应该被覆盖成新的：%q", rels[0].Evidence)
		}
		if rels[0].Weight != 1 {
			t.Fatalf("声明边权重固定 1.0：%v", rels[0].Weight)
		}
	}
}

// supersedes 顺手把目标标成被取代 —— 防两条矛盾结论同时进注入（与 UpdateNote 同一套语义）。
func TestDeclareSupersedesMarksTarget(t *testing.T) {
	db := declTestDB(t)
	old := mkNote(t, db, "默认关掉 onehop")
	cur := mkNote(t, db, "onehop 开了反而掉 hit@1，保持默认关")
	if _, err := db.DeclareNoteRel(NoteRel{Src: cur, Dst: old, Kind: "supersedes",
		Evidence: "bench: 开了 hit@1 18→15"}); err != nil {
		t.Fatal(err)
	}
	n, err := db.NoteByID(old)
	if err != nil {
		t.Fatal(err)
	}
	if n.State != "superseded" || n.SupersededBy != cur {
		t.Fatalf("目标应被标成被 #%d 取代：state=%s superseded_by=%d", cur, n.State, n.SupersededBy)
	}
}

// 零模型重建不能碰声明边（这是 v15 的核心不变量：算出来的东西不能覆盖人的判断）。
func TestBuildNoteLinksKeepsDeclared(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "构建走 pnpm，别用 npm")
	b := mkNote(t, db, "构建走 pnpm，别用 npm 吧")
	if _, err := db.DeclareNoteRel(NoteRel{Src: a, Dst: b, Kind: "related",
		Evidence: "同一件事说了两遍"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.BuildNoteLinks(0.05, 5); err != nil {
		t.Fatal(err)
	}
	var origin, evidence string
	if err := db.R().QueryRow(`SELECT origin, evidence FROM note_links WHERE src = ?1 AND dst = ?2 AND kind = 'related'`,
		a, b).Scan(&origin, &evidence); err != nil {
		t.Fatal(err)
	}
	if origin != "declared" || evidence == "" {
		t.Fatalf("重建把声明边盖成 %s 了（证据 %q）", origin, evidence)
	}
}

// 模型判的 contradicts 也不能盖掉人声明的 contradicts。
func TestJudgeSkipsDeclared(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "构建走 pnpm")
	b := mkNote(t, db, "构建别用 pnpm，改用 bun")
	if _, err := db.DeclareNoteRel(NoteRel{Src: a, Dst: b, Kind: "contradicts",
		Evidence: "两条结论对着干"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetNoteContradicts(a, b, 0.95); err != nil {
		t.Fatal(err)
	}
	var origin string
	if err := db.R().QueryRow(`SELECT origin FROM note_links WHERE src = ?1 AND dst = ?2 AND kind = 'contradicts'`,
		a, b).Scan(&origin); err != nil {
		t.Fatal(err)
	}
	if origin != "declared" {
		t.Fatalf("模型判定覆盖了声明边：origin=%s", origin)
	}
}

// 结论作废 → 以它为一端的声明边标 stale（失效传播，只做一跳）。
func TestStaleNoteRelsOnStateChange(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "构建走 pnpm")
	b := mkNote(t, db, "测试用 go test ./...")
	if _, err := db.DeclareNoteRel(NoteRel{Src: a, Dst: b, Kind: "depends_on", Evidence: "同一套流程"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateNote(b, NotePatch{State: "rejected"}); err != nil {
		t.Fatal(err)
	}
	var stale int
	if err := db.R().QueryRow(`SELECT stale FROM note_links WHERE src = ?1 AND dst = ?2`, a, b).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if stale != 1 {
		t.Fatal("目标被 rejected 后声明边应该标 stale")
	}
	st, err := db.NoteRelStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Stale != 1 || st.Total != 1 {
		t.Fatalf("统计口径不对：%+v", st)
	}
}

func TestNoteRelCandidates(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "沙箱里跑 pnpm build 必失败，改用 go build")
	near := mkNote(t, db, "沙箱里 pnpm build 会失败，用 go build 才行")
	far := mkNote(t, db, "周报每周五生成")
	cands, err := db.NoteRelCandidates(a, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) == 0 || cands[0].Dst != near {
		t.Fatalf("最像的应该是 #%d：%+v", near, cands)
	}
	for _, c := range cands {
		if c.Dst == a {
			t.Fatal("候选不该包含自己")
		}
		if c.Dst == far && len(cands) > 1 {
			t.Fatalf("无关那条不该排在有关系的候选里：%+v", cands)
		}
	}
}

// 删笔记时留审计：声明边标 stale 而不是被删。
func TestDeleteNoteKeepsDeclaredEdgesStale(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "构建走 pnpm")
	b := mkNote(t, db, "构建走 pnpm 吧")
	if _, err := db.DeclareNoteRel(NoteRel{Src: a, Dst: b, Kind: "related", Evidence: "同一件事"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeleteNote(b); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM note_links WHERE src = ?1 AND dst = ?2 AND origin = 'declared' AND stale = 1`,
		a, b).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("硬删后声明边应留成 stale：%d", n)
	}
}

// supersedes 边不该因为“目标确实被取代了”而标 stale —— 那正是这条边要表达的事。
// （2026-11-30 端到端试跑踩到：note accept --rel supersedes:1 之后 note rels 里带 ×。）
func TestSupersedesEdgeStaysFresh(t *testing.T) {
	db := declTestDB(t)
	old := mkNote(t, db, "旧结论：sandbox 里 pnpm build 能用")
	cur := mkNote(t, db, "新结论：sandbox 里 pnpm build 必失败，改用 go build")
	if _, err := db.DeclareNoteRel(NoteRel{Src: cur, Dst: old, Kind: "supersedes",
		Evidence: "实测沙箱跑 pnpm 必报 EPERM"}); err != nil {
		t.Fatal(err)
	}
	rels, err := db.NoteRels(old)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 1 || rels[0].Stale {
		t.Fatalf("supersedes 边不该 stale：%+v", rels)
	}
	// 但别的类型的目标作废时，边确实失去依凭
	dep := mkNote(t, db, "另一条结论")
	if _, err := db.DeclareNoteRel(NoteRel{Src: dep, Dst: old, Kind: "depends_on", Evidence: "前提是 #old"}); err != nil {
		t.Fatal(err)
	}
	rels, err = db.NoteRels(dep)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 1 || !rels[0].Stale {
		t.Fatalf("depends_on 的目标已作废，边应 stale：%+v", rels)
	}
}

// M4 的前置工具：列出「可能该声明关系」的笔记对。
// 它承担的是"把该看的那几十对摆到人面前"，所以**不该出现**的东西比该出现的更重要：
// 已声明的、作废的、跨项目的、一对两行的，都不许出现在清单里。
func TestNoteRelPairCandidates(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "沙箱里跑 pnpm build 必失败，改用 go build")
	b := mkNote(t, db, "沙箱里跑 pnpm build 会失败，改用 go build 构建")
	far := mkNote(t, db, "周报每周五由维护任务生成")
	dead := mkNote(t, db, "沙箱里跑 pnpm build 必失败，改用 go build") // 与 a 几乎一样，但作废
	if _, err := db.UpdateNote(dead, NotePatch{State: "rejected"}); err != nil {
		t.Fatal(err)
	}

	pairs, err := db.NoteRelPairCandidates(0, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	has := func(x, y int64) bool {
		for _, p := range pairs {
			if (p.A == x && p.B == y) || (p.A == y && p.B == x) {
				return true
			}
		}
		return false
	}
	if !has(a, b) {
		t.Fatalf("相似的两条应该出现：%+v", pairs)
	}
	if has(a, far) {
		t.Fatal("不相似的（jaccard≈0）不该占名额")
	}
	if has(a, dead) || has(dead, b) {
		t.Fatal("作废的笔记不该进候选（给它声明关系没意义）")
	}
	// 无向对：一对只能有一行（否则人会看两遍）
	if len(pairs) != 1 {
		t.Fatalf("应有恰好 1 对（无向去重 + 已排除上面那些）：%+v", pairs)
	}

	// 已声明的对不再出现
	if _, err := db.DeclareNoteRel(NoteRel{Src: b, Dst: a, Kind: "depends_on", Evidence: "同一套流程"}); err != nil {
		t.Fatal(err)
	}
	pairs, err = db.NoteRelPairCandidates(0, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 0 {
		t.Fatalf("已声明的对不该再出现：%+v", pairs)
	}

	// 区间过滤：上限压低到 0.01 就什么都不该剩
	pairs, err = db.NoteRelPairCandidates(0, 0.01, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 0 {
		t.Fatalf("上限 0.01 时不该有候选：%+v", pairs)
	}
}

// 评测集生成用的声明对：要两端正文 + jaccard（`bench relset` 只留词面不相似的对）。
func TestNoteDeclaredPairs(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "沙箱里跑 pnpm build 必失败，改用 go build")
	b := mkNote(t, db, "事件去重键是会话内唯一，不是全局唯一")
	if _, err := db.DeclareNoteRel(NoteRel{Src: a, Dst: b, Kind: "depends_on", Evidence: "同一套流程"}); err != nil {
		t.Fatal(err)
	}
	pairs, err := db.NoteDeclaredPairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 1 {
		t.Fatalf("应只有 1 条声明边：%+v", pairs)
	}
	p := pairs[0]
	if p.Src != a || p.Dst != b || p.Kind != "depends_on" {
		t.Fatalf("边属性不对：%+v", p)
	}
	if p.SrcText == "" || p.DstText == "" {
		t.Fatal("两端正文都要带上（生成问题要用）")
	}
	if p.Jac < 0 || p.Jac > 1 {
		t.Fatalf("jaccard 应在 0~1：%v", p.Jac)
	}
	if NoteSessionRef(7) != "note:7" {
		t.Fatalf("伪会话 id 形态变了：%q", NoteSessionRef(7))
	}
}
