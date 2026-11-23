package main

import (
	"fmt"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// requireTierFor 检查"这项能力在当前档位下是否允许"，不允许时给出可执行的下一步。
//
// 这是**唯一**的档位拦截入口：能力是否要模型由 internal/tier 的能力表决定，
// 这里只负责把"库里的档位"喂进去。加新能力时不要另写一套判断。
func requireTierFor(db *store.DB, capKey string) error {
	c, ok := tier.Lookup(capKey)
	if !ok {
		return fmt.Errorf("能力 %q 没有在 internal/tier 登记（加新能力必须登记，否则无法判断要不要模型）", capKey)
	}
	t := tier.Resolve(db.Tier())
	if tier.Allows(t, capKey) {
		return nil
	}
	return fmt.Errorf("`%s` 需要模型（%s），当前档位是 %s。\n"+
		"要启用：mnemo init --tier pro --db <库>    （或临时用 MNEMO_TIER=pro 覆盖）\n"+
		"不想用模型：这条能力可以不做 —— base 档的其它通道照常工作", c.Name, c.Kind, t)
}
