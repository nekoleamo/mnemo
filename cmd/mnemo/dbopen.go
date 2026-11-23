package main

import (
	"fmt"
	"os"

	"github.com/nekoleamo/mnemo/internal/store"
)

// openDBReadOnly 只读命令的库打开方式：库不存在就**报错**，不要顺手建一个空库。
//
// 为什么要单独一个函数（2026-11-26 事故）：`mnemo config weights all` 不带 `--db` 时，
// store.Open 会安静地在 `~/.mnemo/mnemo.db` 建一个 4 KB 的空库 —— 而真语料在
// `Working/mnemo/mnemo.db`。于是"两个库并存"：召回看着能用、只是少了全部语料，
// 且 doctor 的幽灵库检查立刻报警（`docs/bench-tuning.md` §85）。
//
// 写命令（setup / init / index / note add …）该建库就建；**只读命令建库只会制造幽灵**。
func openDBReadOnly(path string) (*store.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("找不到库 %s（先 mnemo setup 或 mnemo init；也可以 --db 指定）", path)
	}
	return store.Open(path)
}
