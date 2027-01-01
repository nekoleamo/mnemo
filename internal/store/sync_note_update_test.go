package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestUpdateNoteFromSyncDoubleCheck 守 store 侧双判（P5 ④）：
//   - 对端时间更早（时钟漂移的旧副本）不许把本机更新的状态压回去；
//   - 状态/标签都没变时不动库（不把 updated_at 推进，免得 --since 反复重导）；
//   - 状态真的变了且时间前进才写。
func TestUpdateNoteFromSyncDoubleCheck(t *testing.T) {
	db := newNoteDB(t)
	id, err := db.AddNote(Note{Project: "demo", Kind: "decision", State: "pending",
		Text: "构建必须走 sandbox.sh", Tags: "构建"})
	if err != nil {
		t.Fatal(err)
	}
	n0, err := db.NoteByTextKind("demo", "decision", "构建必须走 sandbox.sh")
	if err != nil || n0 == nil {
		t.Fatalf("认领不到刚写的笔记：%v", err)
	}
	now := n0.UpdatedAt

	// ① 更旧的时间：拒写（旧副本不能压新值）
	if err := db.UpdateNoteFromSync(id, "rejected", "旧", now-1_000); err != nil {
		t.Fatal(err)
	}
	if got, err := db.NoteByTextKind("demo", "decision", "构建必须走 sandbox.sh"); err != nil || got.State != "pending" {
		t.Fatalf("更旧的时间戳不该改状态：%+v %v", got, err)
	}

	// ② 时间更新但状态/标签都没变：不写（updated_at 保持原值）
	if err := db.UpdateNoteFromSync(id, "pending", "构建", now+60_000); err != nil {
		t.Fatal(err)
	}
	if got, err := db.NoteByTextKind("demo", "decision", "构建必须走 sandbox.sh"); err != nil || got.UpdatedAt != now {
		t.Fatalf("内容没变不该推进 updated_at：%+v %v", got, err)
	}

	// ③ 时间前进 + 状态变了：采纳
	if err := db.UpdateNoteFromSync(id, "accepted", "构建,沙箱", now+120_000); err != nil {
		t.Fatal(err)
	}
	got, err := db.NoteByTextKind("demo", "decision", "构建必须走 sandbox.sh")
	if err != nil || got.State != "accepted" || got.UpdatedAt != now+120_000 || got.Tags != "构建,沙箱" {
		t.Fatalf("更新的状态没采纳：%+v %v", got, err)
	}
}

// TestNormalizeNoteProjectMatchesAddNote 写入口径统一：AddNote 对 project 的归一结果
// 必须与 NormalizeNoteProject 一致（空/纯空白 → "*"、非 repo 走 project.Normalize、
// scope=repo 保留仓库根绝对路径）。sync.go 侧只用 NormalizeNoteProject，notes.go 的
// 内联归一尚未替换（notebytextkind-addnote-project），这条用例钉住两者等价。
func TestNormalizeNoteProjectMatchesAddNote(t *testing.T) {
	db := newNoteDB(t)
	cases := []struct{ project, scope string }{
		{"", "local"},
		{"   ", "local"},
		{"~/Documents/Working/mnemo", "local"},
		{"/Users/someone/Documents/Working/mnemo", "local"},
		{"C:\\Users\\someone\\Working\\mnemo", "local"},
		{"/Users/someone/Documents/Working/mnemo", "repo"},
		{"*", "local"},
		{"demo", "local"},
	}
	for i, c := range cases {
		text := "口径用例 " + string(rune('A'+i))
		id, err := db.AddNote(Note{Project: c.project, Scope: c.scope, Kind: "fact", Text: text})
		if err != nil {
			t.Fatalf("AddNote(%q, %q): %v", c.project, c.scope, err)
		}
		var got, gotScope string
		if err := db.R().QueryRow(`SELECT project, COALESCE(scope,'') FROM notes WHERE id = ?1`, id).Scan(&got, &gotScope); err != nil {
			t.Fatal(err)
		}
		if want := NormalizeNoteProject(c.project, c.scope); got != want {
			t.Fatalf("project 口径分叉：AddNote(%q, scope=%q)=%q，NormalizeNoteProject=%q",
				c.project, c.scope, got, want)
		}
	}
}

// TestInjectSeqForUsesInjectLogIndex InjectSeqFor 按 session 计数不能全表扫 inject_log：
// 写句柄在时补幂等索引，EXPLAIN QUERY PLAN 必须走索引（injectseqfor-count-inject_log）。
func TestInjectSeqForUsesInjectLogIndex(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := db.InjectSeqFor("sess-a"); got != 1 {
		t.Fatalf("空库 seq = %d，期望 1", got)
	}
	rows, err := db.R().Query(`EXPLAIN QUERY PLAN SELECT COUNT(*) FROM inject_log WHERE session_id = ?1`, "sess-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plans []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plans = append(plans, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(plans, " | "), "ix_inject_log_session") {
		t.Fatalf("InjectSeqFor 查询计划没用上 session 索引：%v", plans)
	}
}

// TestImportTombstoneFallsBackToHash 墓碑带正文时先精确匹配，落空再按 hash 认领
// （apply 删除传播不回退 hash 的债务）：本地正文只有大小写/空白差异时精确匹配会漏删。
func TestImportTombstoneFallsBackToHash(t *testing.T) {
	db := newNoteDB(t)
	if _, err := db.AddNote(Note{Project: "demo", Kind: "decision", Text: "Build Via Sandbox"}); err != nil {
		t.Fatal(err)
	}
	res, err := db.ImportTombstone(SyncTombstone{Project: "demo", Kind: "decision", Text: "build  via   sandbox"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res != ImportUpdated {
		t.Fatalf("应删除并返回 ImportUpdated，得到 %v", res)
	}
	if cur, err := db.NoteByTextKind("demo", "decision", "Build Via Sandbox"); err != nil || cur != nil {
		t.Fatalf("笔记应已被删：%+v %v", cur, err)
	}
}

// TestUpdateNoteProjectNormalized `note edit --project` 的写入口径与 AddNote / 同步导入同一份
// （NormalizeNoteProject）：非 repo 作用域走 project.Normalize，scope='repo' 的仓库记忆保留
// 绝对路径（定位键），否则认领键分叉会让墓碑拦截/同步认领落空（2027-01-01 债务）。
func TestUpdateNoteProjectNormalized(t *testing.T) {
	db := newNoteDB(t)
	proj := func(id int64) string {
		t.Helper()
		var p string
		if err := db.R().QueryRow(`SELECT project FROM notes WHERE id = ?1`, id).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	id, err := db.AddNote(Note{Project: "demo", Kind: "fact", Text: "改项目口径"})
	if err != nil {
		t.Fatal(err)
	}
	raw := "/Users/someone/Documents/Working/mnemo"
	if ok, err := db.UpdateNote(id, NotePatch{Project: raw}); err != nil || !ok {
		t.Fatalf("UpdateNote: ok=%v err=%v", ok, err)
	}
	if got, want := proj(id), NormalizeNoteProject(raw, "local"); got != want {
		t.Fatalf("UpdateNote 的 project 应与 AddNote 同口径：%q，期望 %q", got, want)
	}
	rid, err := db.AddNote(Note{Project: "/tmp/repo", Scope: "repo", Kind: "fact", Text: "仓库记忆"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := db.UpdateNote(rid, NotePatch{Project: raw}); err != nil || !ok {
		t.Fatalf("UpdateNote(repo): ok=%v err=%v", ok, err)
	}
	if got := proj(rid); got != raw {
		t.Fatalf("scope=repo 的笔记改 project 不该归一：%q", got)
	}
	if ok, err := db.UpdateNote(9999, NotePatch{Project: "x"}); err != nil || ok {
		t.Fatalf("不存在的 id 应返回 false：ok=%v err=%v", ok, err)
	}
	// 纯空白 project 与空串同义（不改该字段），不得被原样写入。
	before := proj(id)
	if ok, err := db.UpdateNote(id, NotePatch{Project: "   "}); err != nil || !ok {
		t.Fatalf("UpdateNote(纯空白): ok=%v err=%v", ok, err)
	}
	if got := proj(id); got != before {
		t.Fatalf("纯空白 project 不该改写已有值：%q，期望保持 %q", got, before)
	}
}
