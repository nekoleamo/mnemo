// 子串路的开关必须看得见"索引已经被瘦身"这件事。
//
// 以前 trgmOnFor 只看 env 与字数：SlimIndex 删掉 events_trgm 之后，每次召回仍会发
// 2~6 条必败查询（主路 / OR 兜底 / PRF），错误在 alive>0 时被丢弃 —— 不报错、不提示，
// 只是白花时间。这里钉住：缺表时这路直接关，恢复表后照旧。
package retrieve

import (
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

func TestSlimIndexTurnsOffTrgmLane(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "probe.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	// 全局缓存：本轮结束时归零，别把"缺表"漏给同包其它用例。
	t.Cleanup(func() { trgmTableState.Store(0) })

	const q = "沙箱校验为什么不生效"
	New(db)
	if !trgmOnFor(q) {
		t.Fatal("有 events_trgm 时子串路应是开的（否则这条用例测不到东西）")
	}
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("SlimIndex: %v", err)
	}
	New(db)
	if trgmOnFor(q) {
		t.Fatal("瘦身后子串路必须关掉（否则每次召回都在发必败查询）")
	}
}
