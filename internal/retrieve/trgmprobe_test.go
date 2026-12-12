// 子串路的开关必须看得见"索引已经被瘦身"这件事，而且**只影响这一个库**。
//
// 以前 trgmOnFor 只看 env 与字数：SlimIndex 删掉 events_trgm 之后，每次召回仍会发
// 2~6 条必败查询（主路 / OR 兜底 / PRF），错误在 alive>0 时被丢弃 —— 不报错、不提示，
// 只是白花时间。探到的结果挂在 Recaller 上：同进程同时开 slim 库与普通库是正常用法，
// 包级状态会被最后一次 New 覆写，普通库会静默丢掉子串路。
package retrieve

import (
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

func TestSlimIndexTurnsOffTrgmLane(t *testing.T) {
	dir := t.TempDir()
	slimPath := filepath.Join(dir, "slim.db")
	fullPath := filepath.Join(dir, "full.db")

	full, err := store.Open(fullPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer full.Close()
	thick := New(full)
	if !thick.trgmTable {
		t.Fatal("有 events_trgm 的库应判为「开」（否则这条用例测不到东西）")
	}

	slim, err := store.Open(slimPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer slim.Close()
	if err := slim.SlimIndex(); err != nil {
		t.Fatalf("SlimIndex: %v", err)
	}
	thin := New(slim)
	if thin.trgmTable {
		t.Fatal("瘦身库应判为「缺」（否则每次召回都在发必败查询）")
	}

	// 关键：两个 Recaller 并存时互不影响 —— 这也是"不许挂包级变量"的原因。
	if !thick.trgmTable {
		t.Fatal("开过瘦身库之后，普通库的判定被改掉了（包级状态泄漏）")
	}
	const q = "沙箱校验为什么不生效"
	if !trgmOnFor(q, thick.trgmTable) {
		t.Fatal("普通库的子串路应仍是开的")
	}
	if trgmOnFor(q, thin.trgmTable) {
		t.Fatal("瘦身库的子串路必须关掉")
	}
	// lane.ok 才是真正决定"发不发查询"的那一位
	if !laneOK(buildLanes(q, "", false, 0, thick.trgmTable), "trgm") {
		t.Fatal("普通库应带一条可跑的子串路")
	}
	if laneOK(buildLanes(q, "", false, 0, thin.trgmTable), "trgm") {
		t.Fatal("瘦身库不该再发子串路查询（lane.ok 应该已经是 false）")
	}
}

// laneOK 取某条 lane 的 ok 位（没有这条 lane 也算 false）。
func laneOK(ls []lane, name string) bool {
	for _, l := range ls {
		if l.name == name {
			return l.ok
		}
	}
	return false
}
