package retrieve

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// benchDB 造一个 40 会话 / 200 事件的库，供 BenchmarkRecall 用。
// 目的不是"测到真实语料的数字"（那是 `bench eval` 的活），而是给
// `go test -bench` 一个稳定基线：改一行余弦、动一个 SQL，这里就会立刻看出来。
func benchDB(b *testing.B) *store.DB {
	b.Helper()
	db, err := store.Open(filepath.Join(b.TempDir(), "mnemo.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		sid := fmt.Sprintf("01bench%03d-aaaa-bbbb-cccc-dddddddddddd", i)
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi',?,?,?,5)`, sid, fmt.Sprintf("/tmp/p%d", i%7), int64(1700000000000+i), fmt.Sprintf("会话%d 沙箱与索引", i)); err != nil {
			b.Fatal(err)
		}
		var evs []store.EventRow
		for j := 0; j < 5; j++ {
			evs = append(evs, store.EventRow{
				SessionID: sid, TurnIdx: j + 1, TS: int64(1700000000000 + i*10 + j),
				Role: "assistant", Kind: "turn",
				Text: fmt.Sprintf("第%d个会话的第%d轮：沙箱执行走 tools/sandbox.sh，构建脚本用 make 增量索引 %d", i, j, j),
			})
		}
		if _, err := db.InsertEvents(evs); err != nil {
			b.Fatal(err)
		}
	}
	return db
}

// BenchmarkRecall 主链路召回（两段式 + 早停）；b.N 次同一 query。
func BenchmarkRecall(b *testing.B) {
	db := benchDB(b)
	r := New(db)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := r.Recall(context.Background(), "沙箱里跑构建脚本", DefaultOptions()); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSearchMode 带 mode 渲染的路径（多一层预算裁剪与文本拼装）。
func BenchmarkSearchMode(b *testing.B) {
	db := benchDB(b)
	r := New(db)
	m, err := ParseMode("recall")
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := r.SearchWith(context.Background(), "沙箱里跑构建脚本", m, DefaultOptions()); err != nil {
			b.Fatal(err)
		}
	}
}
