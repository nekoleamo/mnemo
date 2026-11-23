package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestDeadTablesCoverRemovedPseudoDoc 清单必须含 session_docs（2026-11-27 发现的三张漏网表）。
//
// 为什么钉：schema.sql 里写着"v11 已整段删除、连同表一起"，但那只描述**新库**的形状；
// 一路升级上来的老库里它们还在，而 compact 的清单是手写的 —— 漏了就等于永远清不掉。
func TestDeadTablesCoverRemovedPseudoDoc(t *testing.T) {
	want := map[string]bool{
		"session_docs": false, "session_docs_fts": false, "session_docs_cjk": false,
	}
	for _, t2 := range deadTables {
		if _, ok := want[t2]; ok {
			want[t2] = true
		}
	}
	for name, ok := range want {
		if !ok {
			t.Fatalf("死表清单缺 %q（老库里还在，compact 清不掉）", name)
		}
	}
	// 反向守卫：别把新的标题伪文档（v9）当死表删掉
	for _, t2 := range deadTables {
		if t2 == "session_titles" || t2 == "session_titles_fts" {
			t.Fatalf("%q 是 v9 的活表，不能进死表清单", t2)
		}
	}
}

// TestCompactDropsPseudoDocTables 真删一遍：表没了、活表（session_titles）还在。
func TestCompactDropsPseudoDocTables(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// 手工造出老库形状（模拟升级前的遗留）
	for _, ddl := range []string{
		`CREATE TABLE session_docs(session_id TEXT PRIMARY KEY, text TEXT)`,
		`CREATE TABLE session_docs_cjk(session_id TEXT PRIMARY KEY, text TEXT)`,
	} {
		if _, err := db.W().Exec(ddl); err != nil {
			t.Fatalf("造老表: %v", err)
		}
	}
	db.Close()

	if out, err := runCLI(t, "db", "compact", "--db", dbPath); err != nil {
		t.Fatalf("db compact: %v\n%s", err, out)
	}
	reopened, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer reopened.Close()
	var n int
	if err := reopened.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'session_docs%'`).Scan(&n); err != nil {
		t.Fatalf("查表: %v", err)
	}
	if n != 0 {
		t.Fatalf("死表应被删干净，还剩 %d 张", n)
	}
	titleCount := 0
	if err := reopened.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'session_titles'`).Scan(&titleCount); err != nil || titleCount != 1 {
		t.Fatalf("session_titles 不该被删（err=%v count=%d）", err, titleCount)
	}
	_ = os.Remove(dbPath)
}
