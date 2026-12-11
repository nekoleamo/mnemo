// 门面单测:能开库、能写一条会话+事件、能召回、能解析档位。
//
// 这条用例的价值不在"测引擎"(引擎自己有 100 多条),而在**验证门面本身没写错**:
// 类型别名接得上、函数转发对得上、闭包能编译链接(宿主内嵌时的最小闭环)。
package mnemoapi

import (
	"context"
	"path/filepath"
	"testing"
)

func TestFacadeEndToEnd(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "m.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if err := db.UpsertSource(Source{ID: "gah", Kind: "harness", Root: dir}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
	now := NowMS()
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "gah", Harness: "gah", Title: "测试会话", StartedAt: now}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	n, err := db.InsertEvents([]EventRow{
		{SessionID: "s1", TS: now, Role: "user", Kind: "message", Text: "为什么 sandbox 校验不生效"},
		{SessionID: "s1", TS: now + 1, Role: "assistant", Kind: "message", Text: "因为宿主没装配 ctx.sandbox"},
	})
	if err != nil || n == 0 {
		t.Fatalf("InsertEvents: n=%d err=%v", n, err)
	}

	r := NewRecaller(db)
	hits, st, err := Recall(context.Background(), r, "sandbox 校验", DefaultOptions())
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(hits) == 0 {
		t.Fatalf("应召回刚写入的会话(stats=%+v)", st)
	}
	if hits[0].SessionID != "s1" {
		t.Fatalf("命中的会话不对: %+v", hits[0])
	}

	tier, err := ParseTier("base")
	if err != nil || tier == "" {
		t.Fatalf("ParseTier: %q %v", tier, err)
	}
}

// TestOpenReadOnly 只读打开:能读、写入通道为空(宿主检索路径只该用这个)。
func TestOpenReadOnly(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "m.db")
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	ro, err := OpenRead(p)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer func() { _ = ro.Close() }()
	if ro.Writable() {
		t.Fatal("只读打开不该拿到写通道")
	}
}
