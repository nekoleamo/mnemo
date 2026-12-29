package retrieve

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

func seedMany(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	var evs []store.EventRow
	for i := 0; i < 12; i++ {
		sid := "session" + string(rune('a'+i))
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title) VALUES (?, 'pi','pi','/tmp/proj',?,?)`,
			sid, 1700000000000+int64(i), strings.Repeat("沙箱排查", 20)); err != nil {
			t.Fatal(err)
		}
		body := strings.Repeat("沙箱执行失败：permission denied。", 200) // ≈8KB，逼出截断与预算裁剪
		evs = append(evs, store.EventRow{SessionID: sid, TurnIdx: i + 1, TS: int64(i), Role: "tool", Kind: "tool_result", ToolName: "bash", Text: body})
	}
	if _, err := db.InsertEvents(evs); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestSearchWithHonorsAsOf --mode 渲染路径（SearchWith）必须把调用方的过滤参数带进 Recall：
// 以前这里手写 Options 字面量，丢了 AsOf/NoLog —— `recall --as-of X --mode recall` 静默不过滤
// （2026-12-29 审查 high）。
func TestSearchWithHonorsAsOf(t *testing.T) {
	db := seedMany(t)
	r := New(db)
	before := int64(1600000000000) // seedMany 的会话在 1700000000000+（2023-11）
	after := int64(1800000000000)
	for _, m := range []Mode{ModeRecall, ModeContext, ModeInject} {
		res, err := r.SearchWith(context.Background(), "沙箱", m, Options{AsOf: before, NoLog: true})
		if err != nil {
			t.Fatalf("mode=%s as-of 之前: %v", m, err)
		}
		if len(res.Hits) != 0 {
			t.Errorf("mode=%s as-of 之前的会话不该被召回，得到 %d 条", m, len(res.Hits))
		}
		res, err = r.SearchWith(context.Background(), "沙箱", m, Options{AsOf: after, NoLog: true})
		if err != nil {
			t.Fatalf("mode=%s as-of 之后: %v", m, err)
		}
		if len(res.Hits) == 0 {
			t.Errorf("mode=%s as-of 之后的会话应该能召回", m)
		}
	}
	// NoLog 也要透传（否则评测查询会污染 query_log 的零命中名单）
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM query_log`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("NoLog=true 时不该写 query_log，实际 %d 行", n)
	}
}

// TestModeBudgets 每个 mode 的返回必须落在自己的硬预算内。
func TestModeBudgets(t *testing.T) {
	db := seedMany(t)
	r := New(db)
	for _, m := range []Mode{ModeRecall, ModeContext, ModeFix, ModeOrient, ModeBlame} {
		res, err := r.Search(context.Background(), "沙箱", m)
		if err != nil {
			t.Fatalf("%s: %v", m, err)
		}
		b := BudgetFor(m)
		if res.Bytes > b.MaxBytes {
			t.Errorf("mode=%s 返回 %d B 超预算 %d B", m, res.Bytes, b.MaxBytes)
		}
		if len(res.Text) != res.Bytes {
			t.Errorf("mode=%s Bytes 与实际不一致", m)
		}
		if res.EstTokens != (res.Bytes+3)/4 {
			t.Errorf("mode=%s est_tokens 口径不一致", m)
		}
		t.Logf("mode=%-8s %4d B ≈%4d token", m, res.Bytes, res.EstTokens)
	}
}

// TestNoHitsBudget 未命中响应必须 ≤100B（冗长的"没找到"会把模型带进死胡同）。
func TestNoHitsBudget(t *testing.T) {
	if n := len(NoHitText); n > 100 {
		t.Fatalf("未命中响应 %d B，超 100B 上限", n)
	}
	db := seedMany(t)
	r := New(db)
	res, err := r.Search(context.Background(), "zzz绝不存在的词zzz", ModeRecall)
	if err != nil {
		t.Fatal(err)
	}
	if !res.NoHits || res.Bytes > 100 {
		t.Fatalf("未命中响应不对: no_hits=%v bytes=%d", res.NoHits, res.Bytes)
	}
}

// TestEarlyStop top1 分数是第二名 2 倍以上时只返回 1 条全文。
func TestEarlyStop(t *testing.T) {
	hits := []Hit{
		{SessionID: "s1", Title: "强命中", Score: 1.0, Matches: 9, Event: EventHit{Text: "x"}},
		{SessionID: "s2", Title: "弱命中", Score: 0.1, Matches: 1, Event: EventHit{Text: "y"}},
	}
	out := render(hits, ModeRecall, BudgetFor(ModeRecall))
	if !strings.Contains(out, "早停") {
		t.Fatalf("未触发早停: %q", out)
	}
	if strings.Contains(out, "弱命中") {
		t.Fatalf("早停后不该出现弱命中条目: %q", out)
	}
}

// TestRenderTrimsToBudget 构造必然超预算的输入，验证裁剪后仍保留 top1 且不越界。
func TestRenderTrimsToBudget(t *testing.T) {
	b := BudgetFor(ModeRecall)
	var hits []Hit
	for i := 0; i < 8; i++ {
		hits = append(hits, Hit{
			SessionID: "s" + string(rune('0'+i)),
			Title:     strings.Repeat("长标题", 30),
			Score:     1.0 / float64(i+1),
			Event:     EventHit{Text: strings.Repeat("长正文", 2000)},
		})
	}
	out := render(hits, ModeRecall, b)
	if len(out) > b.MaxBytes {
		t.Fatalf("渲染 %d B 超预算 %d B", len(out), b.MaxBytes)
	}
	if !strings.HasPrefix(out, "s0") {
		t.Fatalf("裁剪把 top1 丢了: %q", out[:40])
	}
}

// TestParseMode 单工具按 mode 分档：未知 mode 必须报错（否则调用方拿到畸形预算）。
func TestParseMode(t *testing.T) {
	for _, s := range []string{"recall", "context", "fix", "orient", "blame"} {
		if got, err := ParseMode(s); err != nil || string(got) != s {
			t.Fatalf("ParseMode(%q) = %v, %v", s, got, err)
		}
	}
	if got, err := ParseMode(""); err != nil || got != ModeRecall {
		t.Fatalf("空 mode 应默认 recall: %v, %v", got, err)
	}
	if _, err := ParseMode("orient2"); err == nil {
		t.Fatal("未知 mode 应报错")
	}
}
