package retrieve

import (
	"context"
	"fmt"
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

// 端到端：对端**不在候选**时提示也要出现（M3 的核心场景，方案 §8.4 说的“提示式引入”）。
//
// 为什么这条必须独立测：M4 的方案里原本要写一段“把矛盾对端拉进来”的代码，后来发现
// M3 的 `Conflicts` 已经带着对端正文（渲染只需要 id + 文本，不需要它成为一条命中）。
// 这条测试把这个判断钉住：A 命中、B 因为词面无关完全没进候选，提示里仍然有 B。
func TestInjectShowsConflictWhenPeerNotRetrieved(t *testing.T) {
	t.Setenv("MNEMO_NOTE_GATE", "0") // 笔记层有人话门：测试查询要能进笔记路
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "默认关掉 onehop 引用链加成"})
	if err != nil {
		t.Fatal(err)
	}
	// B 与 A 词面完全无关：它不该被这条查询召回
	b, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "开关全开更好，实测反而降了准确率"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeclareNoteRel(store.NoteRel{Src: a, Dst: b, Kind: "contradicts",
		Evidence: "note:12 实测开了掉 hit@1"}); err != nil {
		t.Fatal(err)
	}

	r := &Recaller{db: db}
	res, err := r.Search(context.TODO(), "onehop 引用链加成", ModeInject)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, fmt.Sprintf("与 #%d 结论相反", b)) {
		t.Fatalf("对端没进候选时也该提示它相反：\n%s", res.Text)
	}
	if strings.Contains(res.Text, "开关全开更好") && !strings.Contains(res.Text, "⚠") {
		t.Fatalf("对端不该作为命中行出现（只该出现在提示里）：\n%s", res.Text)
	}
	for _, h := range res.Hits {
		if h.SessionID == NoteSessionID(b) {
			t.Fatalf("对端不该成为一条命中（它词面无关）：%+v", h)
		}
	}
}

// query_log 必须能看出"命中了哪条笔记"（2026-11-30 修的真 bug）。
//
// 笔记是伪会话、`Event.EventID` 恒为 0，以前一律写 0 → `store.NoteHits`（数 `note:<id>`）
// 从来没数据，它支撑的"常被命中的笔记提升 importance"从上线起就是空转。
func TestQueryLogRecordsNoteIDs(t *testing.T) {
	t.Setenv("MNEMO_NOTE_GATE", "0")
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "沙箱里跑 pnpm build 必失败，改用 go build"})
	if err != nil {
		t.Fatal(err)
	}

	r := &Recaller{db: db}
	if _, err := r.Search(context.TODO(), "pnpm build 沙箱", ModeInject); err != nil {
		t.Fatal(err)
	}
	var picked string
	if err := db.R().QueryRow(`SELECT COALESCE(picked_ids,'') FROM query_log ORDER BY ts DESC LIMIT 1`).Scan(&picked); err != nil {
		t.Fatal(err)
	}
	want := NoteSessionID(id)
	if !strings.Contains(picked, want) {
		t.Fatalf("picked_ids 应含完整的 %s（含则 NoteHits 数得到），得到 %q", want, picked)
	}
	if strings.Contains(picked, "0,") || picked == "0" {
		t.Fatalf("不该再出现凭空写出的 0：%q", picked)
	}
	// 端到端：反馈提升那条路真的能数到它
	hits, err := db.NoteHits(0)
	if err != nil {
		t.Fatal(err)
	}
	if hits[id] == 0 {
		t.Fatalf("NoteHits 应该数到 #%d：%+v", id, hits)
	}
}

// 关系通道（M4）：只在词法饿着时把**声明对端**带进来，分数跟在源后面。
func TestNoteRelChannel(t *testing.T) {
	t.Setenv("MNEMO_NOTE_GATE", "0")
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	src, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "备份中心第二轮瘦身删掉了镜像里的大块头"})
	if err != nil {
		t.Fatal(err)
	}
	// 对端与源词面不相似（jac < 0.12），所以词法永远看不见它
	dst, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "13GB 到 0.61GB 的整顿过程"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeclareNoteRel(store.NoteRel{Src: dst, Dst: src, Kind: "depends_on", Evidence: "第二轮建立在第一轮结果上"}); err != nil {
		t.Fatal(err)
	}
	r := &Recaller{db: db}

	// 关着：只有源（词法命中）。默认已改成 0.9，所以这里要显式设 0。
	t.Setenv("MNEMO_NOTE_REL_W", "0")
	off := r.noteHits(context.TODO(), store.NoteBigram("备份中心第二轮瘦身"), "p", 0, false)
	if _, ok := off[NoteSessionID(dst)]; ok {
		t.Fatalf("关着时不该带进对端：%+v", off)
	}
	// 开着：对端被带进来，且分数低于源（跟在后面而不是抢第一）
	t.Setenv("MNEMO_NOTE_REL_W", "0.3")
	on := r.noteHits(context.TODO(), store.NoteBigram("备份中心第二轮瘦身"), "p", 0, false)
	got, ok := on[NoteSessionID(dst)]
	if !ok {
		t.Fatalf("开着时该把声明对端带进来：%+v", on)
	}
	if srcScore := on[NoteSessionID(src)]; got > srcScore {
		t.Fatalf("对端分数 %v 不该超过源 %v（关系是\"跟在后面\"不是\"抢第一\"）", got, srcScore)
	}
	// 词法没饿着（候选 ≥ 5）+ 显式开了旧门：不许开发现通道。
	// 默认不 gate（判据坏的，见 notes.go 与 registry 的注释），所以这里要显式设 GATE=1。
	t.Setenv("MNEMO_NOTE_REL_GATE", "1")
	dense := r.noteHits(context.TODO(), store.NoteBigram("备份中心第二轮瘦身"), "p", 5, false)
	if _, ok := dense[NoteSessionID(dst)]; ok {
		t.Fatalf("词法充足时不该带进对端：%+v", dense)
	}
}

// contradicts / related 不参与排名（前者有专门的提示通道，后者是相似度第二遍）。
func TestNoteRelChannelKindFilter(t *testing.T) {
	t.Setenv("MNEMO_NOTE_GATE", "0")
	t.Setenv("MNEMO_NOTE_REL_W", "0.3")
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	src, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "备份中心第二轮瘦身删掉了镜像里的大块头"})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "完全无关的另一句结论"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeclareNoteRel(store.NoteRel{Src: src, Dst: peer, Kind: "contradicts", Evidence: "两条对着干"}); err != nil {
		t.Fatal(err)
	}
	got := (&Recaller{db: db}).noteHits(context.TODO(), store.NoteBigram("备份中心第二轮瘦身"), "p", 0, false)
	if _, ok := got[NoteSessionID(peer)]; ok {
		t.Fatalf("contradicts 不该进排名（它有专门的提示通道）：%+v", got)
	}
}
