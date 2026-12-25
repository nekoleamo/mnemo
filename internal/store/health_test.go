package store

import (
	"path/filepath"
	"testing"
)

func TestHealthSnapshot(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "pi", Harness: "pi", Project: "/tmp/p", StartedAt: 1, Title: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "user", Kind: "turn", Text: "记忆系统"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveCursor("pi", `{"files":{"/tmp/x/a.jsonl":{"offset":10,"size":10}}}`); err != nil {
		t.Fatal(err)
	}

	srcs, err := db.SourceHealthAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(srcs) != 1 {
		t.Fatalf("源数量 = %d", len(srcs))
	}
	s := srcs[0]
	if s.Sessions != 1 {
		t.Fatalf("会话数 = %d", s.Sessions)
	}
	if s.LastOKAt == 0 {
		t.Fatalf("last_ok_at 未写入（doctor 靠它判停更）")
	}
	if s.LastError != "" {
		t.Fatalf("不该有错误: %q", s.LastError)
	}

	// 失败必须落库（静默失败是头号敌人）
	if err := db.FailCursor("pi", errStatusForTest{}); err != nil {
		t.Fatal(err)
	}
	srcs, _ = db.SourceHealthAll()
	if srcs[0].LastError == "" || srcs[0].ErrAt == 0 {
		t.Fatalf("失败未记录: %+v", srcs[0])
	}

	c, err := db.CountsNow()
	if err != nil {
		t.Fatal(err)
	}
	if c.Sessions != 1 || c.Events != 1 {
		t.Fatalf("计数不对: %+v", c)
	}
	if size, mod, err := db.Stat(); err != nil || size == 0 || mod == 0 {
		t.Fatalf("Stat 不对: size=%d mod=%d err=%v", size, mod, err)
	}
	if v, err := db.MetaGet("tier"); err != nil || v != "base" {
		t.Fatalf("MetaGet(tier) = %q, err=%v", v, err)
	}
	if v, err := db.MetaGet("不存在"); err != nil || v != "" {
		t.Fatalf("MetaGet 缺失键应返回空: %q, err=%v", v, err)
	}
}

type errStatusForTest struct{}

func (errStatusForTest) Error() string { return "模拟索引失败" }

// TestSourcesAllReportsEnabled 批 3（2026-12-25）：SourcesAll 要带 enabled，
// 索引循环靠它跳过停用源（否则停用源游标仍被推进，重新启用后静默漏索引）。
func TestSourcesAllReportsEnabled(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSource(Source{ID: "claude", Kind: "jsonl", Root: "/tmp/y"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.SetSourceEnabled("claude", false); err != nil || !ok {
		t.Fatalf("停用失败：%v ok=%v", err, ok)
	}
	srcs, err := db.SourcesAll()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, s := range srcs {
		got[s.ID] = s.Enabled
	}
	if !got["pi"] || got["claude"] {
		t.Fatalf("Enabled 不对：%+v", got)
	}
}
