package store

import (
	"path/filepath"
	"testing"
)

// TestNoteNeighborSessions 引用链 1-hop 的落点查询：种子会话 → 笔记 → 边 → 邻居笔记的会话。
//
// 这个测试盯三件事：只认 accepted/provisional 且未取代的笔记、双向取边、
// 排除种子自己（否则"传播"会把分加回它自己，看着有作用其实只是自我强化）。
func TestNoteNeighborSessions(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	mk := func(project, text, state, source string) int64 {
		t.Helper()
		id, err := db.AddNote(Note{Project: project, Kind: "decision", State: state, Text: text, SourceSession: source})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := mk("p", "构建走 sandbox-run.sh", "accepted", "s-a")
	b := mk("p", "测试前必须先构建，同样走 sandbox-run.sh", "accepted", "s-b")
	c := mk("p", "构建走 sandbox.sh（已作废）", "superseded", "s-c")
	d := mk("p", "构建走 sandbox-run.sh 的细节补充", "accepted", "")
	if _, err := db.W().Exec(`INSERT INTO note_links(src, dst, kind, weight, built_at) VALUES
		(?1,?2,'related',0.8,1), (?1,?3,'related',0.9,1), (?1,?4,'related',0.5,1)`, a, b, c, d); err != nil {
		t.Fatal(err)
	}
	got, err := db.NoteNeighborSessions([]string{"s-a"}, 50)
	if err != nil {
		t.Fatal(err)
	}
	if w, ok := got["s-b"]; !ok || w != 0.8 {
		t.Fatalf("s-b 应被传到位（w=0.8）：%+v", got)
	}
	if _, ok := got["s-c"]; ok {
		t.Fatalf("superseded 笔记的会话不该被传播：%+v", got)
	}
	if len(got) != 1 {
		t.Fatalf("只该有 s-b 一个落点（无 source_session 的笔记不算）：%+v", got)
	}
	// 反向边：从 s-b 出发也到得了 s-a（BuildNoteLinks 只保头 K 条，i→j 不一定有 j→i）
	back, err := db.NoteNeighborSessions([]string{"s-b"}, 50)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := back["s-a"]; !ok {
		t.Fatalf("反向边也该走得到 s-a：%+v", back)
	}
	if _, ok := back["s-b"]; ok {
		t.Fatalf("不该把种子自己放进结果：%+v", back)
	}
	// 空种子
	if m, err := db.NoteNeighborSessions(nil, 50); err != nil || len(m) != 0 {
		t.Fatalf("空种子应返回空：%+v err=%v", m, err)
	}
}
