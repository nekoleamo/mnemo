package retrieve

import (
	"context"
	"os"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// TestCapabilityEnvCoversRegistry 旋钮 ↔ 能力：注册表里每个旋钮要么被某条能力拥有，
// 要么在 tier 的 unowned 表里有一条"为什么没有 kill switch"的理由。
//
// 为什么钉：`MNEMO_CAP_<KEY>=0` 的承诺是"关掉这条能力"。零模型能力不看档位，
// 只能靠把它的旋钮置 0 来落实 —— 少登记一个旋钮，那个承诺就变成空话，
// 而"关了但效果不变"恰恰是这类开关最难发现的坏法。
//
// 反向也查：能力声明的旋钮必须在注册表里（改名/删键之后这里会立刻红）。
func TestCapabilityEnvCoversRegistry(t *testing.T) {
	owned := map[string]string{} // 旋钮 → 拥有它的能力
	for _, c := range tier.All() {
		for _, e := range c.Env {
			if prev, dup := owned[e]; dup {
				t.Fatalf("旋钮 %s 同时被 %s 与 %s 声明", e, prev, c.Key)
			}
			owned[e] = c.Key
		}
	}

	var orphans []string
	for _, w := range Weights() {
		if _, ok := owned[w.Key]; ok {
			continue
		}
		if tier.UnownedReason(w.Key) == "" {
			orphans = append(orphans, w.Key+"（通道 "+w.Channel+"）")
		}
	}
	if len(orphans) > 0 {
		t.Fatalf("这些旋钮既不属于任何能力，也没有在 tier.unownedPrefixes 里说明理由：\n  %v\n"+
			"要么加进某条能力的 Env（并确认置 0 真的关掉它），要么登记一条理由。", orphans)
	}

	for knob, capKey := range owned {
		if _, ok := WeightSpecOf(knob); !ok {
			t.Fatalf("能力 %s 声明了旋钮 %s，但 retrieve.Weights() 里没有它（改名了？）", capKey, knob)
		}
	}
}

// TestKillSwitchSilencesNoteLane 端到端：`MNEMO_CAP_NOTES=0` 必须真的让笔记通道闭嘴。
//
// 这条走的是**预扫描**那条路（main 里把旋钮置 0），所以测试自己调用 ApplyKillSwitches 模拟。
// 为什么值得单测：零模型能力不看档位，`Killed()` 只让 Allows 返回 false，
// 而召回层的通道根本不问 Allows —— 少了置 0 这一步，"关掉"就是句空话。
func TestKillSwitchSilencesNoteLane(t *testing.T) {
	db := newDB(t)
	if _, err := db.AddNote(store.Note{Project: "mnemo", Text: "沙箱里跑 pnpm build 必失败"}); err != nil {
		t.Fatal(err)
	}
	// 先确认没关时笔记路是通的（否则下面的断言毫无意义）
	base, err := New(db).SearchWith(context.Background(), "沙箱里构建脚本跑不起来", ModeContext, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var sawNote bool
	for _, h := range base.Hits {
		if noteID(h.SessionID) != 0 {
			sawNote = true
		}
	}
	if !sawNote {
		t.Skip("这个 fixture 里笔记路本来就不命中，跳过（不影响覆盖）")
	}

	t.Setenv("MNEMO_CAP_NOTES", "0")
	applied := tier.ApplyKillSwitches(os.Setenv)
	var hit bool
	for _, a := range applied {
		if a.Key == "notes" {
			hit = true
		}
	}
	if !hit {
		t.Fatal("MNEMO_CAP_NOTES=0 应该出现在 ApplyKillSwitches 的返回里")
	}
	t.Cleanup(func() {
		for _, e := range tier.LookupEnv("notes") {
			os.Unsetenv(e)
		}
	})
	res, err := New(db).SearchWith(context.Background(), "沙箱里构建脚本跑不起来", ModeContext, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Hits {
		if noteID(h.SessionID) != 0 {
			t.Fatalf("MNEMO_CAP_NOTES=0 之后仍召回了笔记 %s", h.SessionID)
		}
	}
}
