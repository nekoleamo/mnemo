package store

import (
	"path/filepath"
	"testing"
)

// TestInjectKeysRecognizesMark 判别片段 #m:<sid>:<seq> 必须被 InjectKeys 原样收进 keys
// （它含数字/冒号，正常形状过滤会把它当 id 丢掉 → adopt 分母又掉回 55%）。
func TestInjectKeysRecognizesMark(t *testing.T) {
	rendered := "> 历史记忆（mnemo，可能相关）：参考数据\n- 会话标题 · mnemo · 01abcdef：正文摘要\n#m:01abcdef:7\n"
	keys := InjectKeys(rendered, 6)
	found := false
	for _, k := range keys {
		if k == "#m:01abcdef:7" {
			found = true
		}
	}
	if !found {
		t.Fatalf("InjectKeys 没认出判别片段：%v", keys)
	}
	// 只有判别片段（没有标题行）也要有一个 key，否则分母会掉
	only := InjectKeys("#m:01abcdef:7\n", 6)
	if len(only) != 1 || only[0] != "#m:01abcdef:7" {
		t.Fatalf("只有片段行时应恰好一个 key：%v", only)
	}
}

// TestInjectSeqFor inject_log 按 session 计数（不新列）：seq 从 1 起、跨行累加、按会话分开。
func TestInjectSeqFor(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := db.InjectSeqFor("sess-a"); got != 1 {
		t.Fatalf("空库 seq = %d，期望 1", got)
	}
	for i := 0; i < 2; i++ {
		if _, err := db.W().Exec(`INSERT INTO inject_log(session_id, ts, hook, bytes, items_json) VALUES ('sess-a', ?1, 'per_turn', 100, '{"sids":[],"keys":[]}')`, NowMS()+int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if got := db.InjectSeqFor("sess-a"); got != 3 {
		t.Fatalf("两次注入后 seq = %d，期望 3", got)
	}
	if got := db.InjectSeqFor("sess-b"); got != 1 {
		t.Fatalf("别的会话 seq = %d，期望 1（按 session 分开计）", got)
	}
}

// TestAdoptWithKeysCountsMark 带判别片段的注入必须计入 WithKeys（分母）：
// 之前只有标题/摘要抽得出才计数，实测占比 55%。
func TestAdoptWithKeysCountsMark(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "sess-a", SourceID: "pi", Harness: "pi", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]EventRow{{SessionID: "sess-a", TurnIdx: 1, TS: NowMS() + 1000, Role: "assistant", Kind: "turn", Text: "后续回复里出现了 #m:01abcdef:7 这个判别片段"}}); err != nil {
		t.Fatal(err)
	}
	items := `{"sids":["sess-a"],"keys":["#m:01abcdef:7"]}`
	if _, err := db.W().Exec(`INSERT INTO inject_log(session_id, ts, hook, bytes, items_json) VALUES ('sess-a', ?1, 'per_turn', 100, ?2)`, NowMS(), items); err != nil {
		t.Fatal(err)
	}
	st, err := db.AdoptStatsOf(NowMS()-86400000, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if st.WithKeys != 1 || st.Adopted != 1 {
		t.Fatalf("判别片段应计入分母且被认出采纳：%+v", st)
	}
	if c := st.ByKind["session"]; c[0] != 1 || c[1] != 1 {
		t.Fatalf("ByKind[session] 应 = [1,1]，实际 %v", c)
	}
}
