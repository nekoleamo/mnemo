package retrieve

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 「结论相反」的声明对端进注入（v15）：防两条矛盾结论一起被当依据。
//
// 只收 declared —— 模型判的 contradicts 不进（库里真实存在一对误判）。

func conflictTestDB(t *testing.T) (*store.DB, int64, int64) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	a, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "默认关掉 onehop"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "onehop 该开着，实测涨 hit@1"})
	if err != nil {
		t.Fatal(err)
	}
	return db, a, b
}

func TestNoteConflictsOnlyDeclared(t *testing.T) {
	db, a, b := conflictTestDB(t)
	// 模型判的（judged）不进注入
	if err := db.SetNoteContradicts(a, b, 0.9); err != nil {
		t.Fatal(err)
	}
	if cs, err := db.NoteConflicts([]int64{a, b}, 80); err != nil || len(cs) != 0 {
		t.Fatalf("judged 边不该进注入：%v %v", cs, err)
	}
	// 人声明的才进，且两个方向都能看见
	if _, err := db.DeclareNoteRel(store.NoteRel{Src: a, Dst: b, Kind: "contradicts",
		Evidence: "note:12 实测开了掉 hit@1"}); err != nil {
		t.Fatal(err)
	}
	cs, err := db.NoteConflicts([]int64{a, b}, 80)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs[a]) != 1 || cs[a][0].NoteID != b {
		t.Fatalf("#%d 应看见与 #%d 相反：%+v", a, b, cs[a])
	}
	if len(cs[b]) != 1 || cs[b][0].NoteID != a {
		t.Fatalf("#%d 应看见与 #%d 相反：%+v", b, a, cs[b])
	}
	if cs[a][0].Evidence == "" {
		t.Fatal("提示要带上证据（人裁决时看的就是它）")
	}
	// 对端正文必须是**对方那句**（写反了就是“跟它相反的那条”指错人）
	if !strings.Contains(cs[a][0].Text, "该开着") {
		t.Fatalf("#%d 看到的是自己那句，不是对端的：%q", a, cs[a][0].Text)
	}
	if !strings.Contains(cs[b][0].Text, "默认关掉") {
		t.Fatalf("#%d 看到的是自己那句，不是对端的：%q", b, cs[b][0].Text)
	}
}

// 结论作废后不再提示：留着会让注入里出现“与一条已作废的结论相反”。
func TestNoteConflictsSkipsStale(t *testing.T) {
	db, a, b := conflictTestDB(t)
	if _, err := db.DeclareNoteRel(store.NoteRel{Src: a, Dst: b, Kind: "contradicts", Evidence: "两条对着干"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateNote(b, store.NotePatch{State: "rejected"}); err != nil {
		t.Fatal(err)
	}
	if cs, err := db.NoteConflicts([]int64{a}, 80); err != nil || len(cs) != 0 {
		t.Fatalf("对端作废后不该再提示：%v %v", cs, err)
	}
}

// 渲染层：⚠ 只跟在命中行后，不占排名名额。
func TestRenderConflictLine(t *testing.T) {
	hits := []Hit{{
		SessionID: NoteSessionID(7),
		Title:     "默认关掉 onehop",
		Score:     2,
		Event:     EventHit{Kind: "note", Text: "默认关掉 onehop"},
		Conflicts: []ConflictRef{{NoteID: 12, Text: "onehop 该开着"}, {NoteID: 15, Text: "开着更好"}},
	}}
	out := render(hits, ModeInject, BudgetFor(ModeInject))
	if !strings.Contains(out, "⚠ 与 #12 结论相反") || !strings.Contains(out, "⚠ 与 #15 结论相反") {
		t.Fatalf("注入里应出现矛盾提示：\n%s", out)
	}
	if !strings.Contains(out, "需人裁决") {
		t.Fatalf("提示要说明这是待人裁决的，不是库的结论：\n%s", out)
	}
	// fix / orient / blame 不给正文，也就不该有提示
	fixOut := render([]Hit{{SessionID: "s1", Event: EventHit{Kind: "tool_result", Text: "x"},
		Conflicts: []ConflictRef{{NoteID: 1, Text: "y"}}}}, ModeFix, BudgetFor(ModeFix))
	if strings.Contains(fixOut, "结论相反") {
		t.Fatalf("fix 模式不该出现矛盾提示：%s", fixOut)
	}
}

// MNEMO_NOTE_CONFLICT=0 能关掉（出问题时不用改代码）。
func TestNoteConflictsSwitch(t *testing.T) {
	db, a, b := conflictTestDB(t)
	if _, err := db.DeclareNoteRel(store.NoteRel{Src: a, Dst: b, Kind: "contradicts", Evidence: "对着干"}); err != nil {
		t.Fatal(err)
	}
	r := &Recaller{db: db}
	hits, err := r.hydrateNotes(context.TODO(), []int64{a}, 80)
	if err != nil {
		t.Fatal(err)
	}
	if got := hits[NoteSessionID(a)]; len(got.Conflicts) != 1 {
		t.Fatalf("默认应带矛盾提示：%+v", got.Conflicts)
	}
	t.Setenv("MNEMO_NOTE_CONFLICT", "0")
	hits, err = r.hydrateNotes(context.TODO(), []int64{a}, 80)
	if err != nil {
		t.Fatal(err)
	}
	if got := hits[NoteSessionID(a)]; len(got.Conflicts) != 0 {
		t.Fatalf("关掉后不该带提示：%+v", got.Conflicts)
	}
}
