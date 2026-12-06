package retrieve

import (
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 召回侧的 orphan 判据必须与 `note verify` 完全一致（否则降权开关就是随机行为）。
//
// 2026-12-04 真库上踩过两次同类 bug：八位短会话 id 被精确匹配打空（假 orphan），
// 以及跨机同步来的笔记（来源在别的机器）被当成"来源被忘了"。

func TestOrphanDetectorMatchesVerify(t *testing.T) {
	db := newDB(t)
	const full = "01a0004f-0000-0000-0000-000000000000"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES (?1,'pi','pi','/tmp/p',1,'t',1)`, full); err != nil {
		t.Fatal(err)
	}
	// ① 短 id（真存在）— 不算 orphan
	short, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "短 id 结论", SourceSession: "01a0004f"})
	if err != nil {
		t.Fatal(err)
	}
	// ② 跨机同步来的（来源在别的机器）— 不算 orphan
	foreign, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "对端结论",
		SourceSession: "ffffeeee-0000-0000-0000-000000000000", SourceForeign: true})
	if err != nil {
		t.Fatal(err)
	}
	// ③ 真的没了 — 算 orphan
	gone, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: "来源已忘",
		SourceSession: "01234567-89ab-cdef-0123-456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}

	r := New(db)
	for _, tc := range []struct {
		id   int64
		want bool
		why  string
	}{
		{short, false, "短 id 指向的会话真实存在"},
		{foreign, false, "跨机同步来的结论不算来源丢失"},
		{gone, true, "会话真的不存在"},
	} {
		if got := r.isOrphanNote(tc.id); got != tc.want {
			t.Fatalf("#%d：isOrphanNote=%v，期望 %v（%s）", tc.id, got, tc.want, tc.why)
		}
	}
}
