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

// TestNoteBigramContract 门面给的 bigram 必须就是 notes_cjk 里那份形状。
//
// 门面没有 AddNote：宿主写笔记只能自己 INSERT，text_bigram 得自己填。填错了**不报错** ——
// 那条记录在中文检索里永远查不到（功能看着在、就是命不中）。所以两头都钉：
// 用 NoteBigram 写、用 NoteBigram 查 → 必须命中；把正文直接当预切列填 → 必须查不到。
func TestNoteBigramContract(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	insert := func(text, bigram string) {
		t.Helper()
		if _, err := db.W().Exec(`INSERT INTO notes(project, scope, kind, state, text, text_bigram, created_at, updated_at)
			VALUES ('gah', 'repo', 'gotcha', 'accepted', ?1, ?2, ?3, ?3)`, text, bigram, NowMS()); err != nil {
			t.Fatalf("插入笔记: %v", err)
		}
	}

	// 查询侧与写入侧必须同一套切法：这条硬编码值变了就说明切词被改过，
	// 存量 text_bigram 会一次性失效（要整库重建），不能悄悄变。
	q := NoteBigram("沙箱校验")
	if q != "沙箱 箱校 校验" {
		t.Fatalf("NoteBigram 切法变了（%q）", q)
	}
	const match = `SELECT COUNT(*) FROM notes_cjk WHERE notes_cjk MATCH ?1`

	insert("沙箱校验不生效时要先看宿主有没有装配 sandbox", NoteBigram("沙箱校验不生效时要先看宿主有没有装配 sandbox"))
	var hit int
	if err := db.R().QueryRow(match, "\""+q+"\"").Scan(&hit); err != nil || hit != 1 {
		t.Fatalf("按 NoteBigram 写、按同一套切法查却查不到（hit=%d err=%v）", hit, err)
	}

	// 反证：正文当预切列填 = 宿主自己漏了这一步，静默查不到才是真实失效模式。
	insert("沙箱校验不生效的另一条", "沙箱校验不生效的另一条")
	if err := db.R().QueryRow(match, "\""+NoteBigram("另一条")+"\"").Scan(&hit); err != nil || hit != 0 {
		t.Fatalf("裸文本当 bigram 竟然命中（hit=%d err=%v）：这条反证失效了", hit, err)
	}
}
