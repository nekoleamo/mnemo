package digest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestBuildCard 建卡：标题/结论/文件/命令/关键词都来自 events，零模型。
func TestBuildCard(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s1','pi','pi','/tmp/proj', 100, '清理下载缓存 越用越大', 3)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "s1", TurnIdx: 1, TS: 100, Role: "user", Kind: "turn", Text: "清理下载缓存 越用越大"},
		{SessionID: "s1", TurnIdx: 2, TS: 101, Role: "assistant", Kind: "turn",
			Text: "根因是缓存按目录累积，清理要按 mtime 排序后再删。"},
		{SessionID: "s1", TurnIdx: 3, TS: 102, Role: "assistant", Kind: "tool_call",
			ToolName: "bash", Text: "du -sh ~/Downloads/cache", Path: "/tmp/proj/clean_cache.go"},
	}); err != nil {
		t.Fatal(err)
	}

	c, err := BuildCard(db, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if c.Title == "" || c.Digest == "" || c.Keywords == "" {
		t.Fatalf("卡字段不该为空：%+v", c)
	}
	for _, want := range []string{"根因", "clean_cache.go", "du"} {
		if !strings.Contains(c.Text, want) {
			t.Fatalf("卡正文缺 %q：%q", want, c.Text)
		}
	}
	if c.EventsN != 3 || c.LastEvent == 0 || c.TS != 100 || c.Project != "/tmp/proj" {
		t.Fatalf("记账字段不对：%+v", c)
	}
	// 批量只建"需要的"
	n, err := BuildCards(db, 0)
	if err != nil || n != 1 {
		t.Fatalf("批量建卡应建 1 张：%d %v", n, err)
	}
	if n, err := BuildCards(db, 0); err != nil || n != 0 {
		t.Fatalf("已建过不该重复建：%d %v", n, err)
	}

	// 落库后能读回，且 FTS 能搜到
	if _, err := db.UpsertCard(c); err != nil {
		t.Fatal(err)
	}
	var hit int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM cards_fts WHERE cards_fts MATCH '"clean_cache"'`).Scan(&hit); err != nil || hit != 1 {
		t.Fatalf("卡的 FTS 应能搜到文件基名：%d %v", hit, err)
	}
}
