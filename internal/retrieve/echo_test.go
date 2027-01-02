package retrieve

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// newEchoDB 造一个带两条会话 + 三条笔记的库：当前会话、历史会话，以及各自来源的笔记。
func newEchoDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := store.NowMS()
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "pi", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"cur-session-0001", "old-session-0001"} {
		if err := db.UpsertSession(store.SessionRow{
			ID: sid, SourceID: "pi", Harness: "pi", Project: "p", StartedAt: now - 3600_000,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.InsertEvents([]store.EventRow{{
			SessionID: sid, TurnIdx: 1, TS: now - 1800_000, Role: "user", Kind: "message",
			Text: "沙箱构建脚本统一走 tools/sandbox.sh",
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.AddNote(store.Note{
		Project: "p", Kind: "decision", State: "accepted",
		Text: "当前会话蒸馏结论：沙箱构建脚本走 tools/sandbox.sh", SourceSession: "cur-session-0001",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{
		Project: "p", Kind: "decision", State: "accepted",
		Text: "历史会话结论：沙箱构建脚本走 tools/sandbox.sh", SourceSession: "old-session-0001",
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

func hasNoteSource(hits []Hit, sid string) bool {
	for _, h := range hits {
		if strings.HasPrefix(h.SessionID, "note:") && h.SourceSession == sid {
			return true
		}
	}
	return false
}

// TestEchoSuppression 回声抑制（P2）：
//   - 同会话来源（note.source_session == 当前 session）的候选被排除，且 echo_blocked 计数；
//   - MNEMO_ECHO=0 时不排除（逃生开关）；
//   - 历史会话来源的笔记不受影响。
func TestEchoSuppression(t *testing.T) {
	db := newEchoDB(t)
	r := New(db)
	q := "沙箱构建脚本"
	opt := Options{Limit: 10, NoLog: true, Session: "cur-session-0001"}

	t.Setenv("MNEMO_ECHO", "1")
	hits, st, err := r.Recall(context.Background(), q, opt)
	if err != nil {
		t.Fatal(err)
	}
	if hasNoteSource(hits, "cur-session-0001") {
		t.Fatalf("同会话来源的笔记应被排除：%+v", hits)
	}
	if !hasNoteSource(hits, "old-session-0001") {
		t.Fatalf("历史会话来源的笔记不该被排除：%+v", hits)
	}
	if st.EchoBlocked == 0 {
		t.Fatal("应记录 echo_blocked 计数")
	}

	t.Setenv("MNEMO_ECHO", "0")
	hitsOff, stOff, err := r.Recall(context.Background(), q, opt)
	if err != nil {
		t.Fatal(err)
	}
	if !hasNoteSource(hitsOff, "cur-session-0001") {
		t.Fatalf("MNEMO_ECHO=0 时不该排除同会话来源：%+v", hitsOff)
	}
	if stOff.EchoBlocked != 0 {
		t.Fatalf("MNEMO_ECHO=0 时 echo_blocked 应为 0：%d", stOff.EchoBlocked)
	}
}

// TestEchoSuppressionWithoutSession 不传 Session（老调用方 / 评测路径）时行为不变。
func TestEchoSuppressionWithoutSession(t *testing.T) {
	db := newEchoDB(t)
	t.Setenv("MNEMO_ECHO", "1")
	hits, st, err := New(db).Recall(context.Background(), "沙箱构建脚本", Options{Limit: 10, NoLog: true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasNoteSource(hits, "cur-session-0001") {
		t.Fatalf("不传 Session 时不该排除任何来源：%+v", hits)
	}
	if st.EchoBlocked != 0 {
		t.Fatalf("不传 Session 时 echo_blocked 应为 0：%d", st.EchoBlocked)
	}
}
