package main

import (
	"fmt"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// capUsable 能力在当前档位下是否可用。
//
// 为什么包一层而不直接调 `tier.Usable`：这个包里到处有名叫 `tier` 的局部变量
// （`--tier` 的值、体检函数的参数、`tierOf(db)` 的返回值），那会遮住包名 tier。
// 遮挡作用域里统一用它，别临时换个 import 别名硬顶 —— 两种写法混着最容易被改错。
func capUsable(db *store.DB, key string) bool { return tier.Usable(db, key) }

// requireCap 两道闸：档位允许 + 能力开关开着。
//
// 与 requireTierFor 的分工：档位答"这一档准不准调模型"，开关答"人有没有要它跑"。
// 两段式能力的**回写/导入**路径用它，而不是 llmBlocked —— 那一步模型已经跑完了，
// 再要求配 llm_cmd 就是拿通道问题挡住一次纯本地写库。
//
// 为什么要统一：2026-12-04 之前 `mnemo model off page-llm|rel-extract|note-contradict`
// 是死键 —— 这几个入口只查档位，开关写了没人读，`model ls` 还显示「关」。
func requireCap(db *store.DB, capKey string) error {
	if err := requireTierFor(db, capKey); err != nil {
		return err
	}
	if !modelcfg.Enabled(db, capKey) {
		return fmt.Errorf("能力 %s 没开：mnemo model on %s（这道闸看 meta 的 cap_%s）", capKey, capKey, capKey)
	}
	return nil
}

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
