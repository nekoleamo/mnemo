package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestOpenRead 只读打开：能读、不建库、写入一律 ErrReadOnly。
//
// 守的是 inject/mcp 的延迟与副作用：它们每轮都跑，绝不能因为"打开库"而
// 建出一个空库、跑一遍迁移、或者抢写锁。
func TestOpenRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mnemo.db")

	// 库还不存在：不能凭空建出来
	if _, err := OpenRead(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("库不存在时应返回 os.ErrNotExist，得到 %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenRead 不该建库：%v", err)
	}

	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.MetaSet("k", "v"); err != nil {
		t.Fatal(err)
	}
	w.Close()

	db, err := OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !db.ReadOnly() {
		t.Fatal("ReadOnly() 应为 true")
	}
	if v, err := db.MetaGet("k"); err != nil || v != "v" {
		t.Fatalf("只读连接应能读到 v，得到 %q %v", v, err)
	}
	if err := db.MetaSet("k", "v2"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("只读连接写入应报 ErrReadOnly，得到 %v", err)
	}
	if err := db.LogQuery(QueryLogRow{Mode: "inject", Q: "q"}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("只读连接记账应报 ErrReadOnly，得到 %v", err)
	}
	// 写连接仍可正常记账（确认上面的错误来自只读，不是 SQL 写坏了）
	w2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()
	if err := w2.LogQuery(QueryLogRow{Mode: "inject", Q: "q"}); err != nil {
		t.Fatalf("写连接记账应成功：%v", err)
	}
	if n, err := w2.RecentQueries(10); err != nil || len(n) != 1 {
		t.Fatalf("应有 1 条记账，得到 %d %v", len(n), err)
	}
}
