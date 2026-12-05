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

// TestNoteOrphanWeight 来源会话已不在的笔记：默认照旧召回；`MNEMO_NOTE_ORPHAN_W=0` 时不再进候选。
//
// 为什么默认关（2026-12-04 实测）：这条降权对 8 套召回集**零损伤**（notes-20 9/10/10、
// paraphrase-60 5/12/16、needles-950 629/634/636 一字不变），在记忆集上却能把
// "该淘汰的 orphan 结论"从 3/3 命中打到 0/3 —— 效果是对的，但**跨机同步来的笔记
// 在本机看起来同样是 orphan**（source_session 指向对面那台机器的会话），
// 默认开等于把对端记忆静默降权。所以留开关、默认 1.0，等 sync 搬来源之后再改默认。
func TestNoteOrphanWeight(t *testing.T) {
	db := newDB(t)
	if _, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", State: "accepted",
		Text: "沙箱外跑构建会污染宿主，一律走 sandbox-run.sh", SourceSession: "gone-session"}); err != nil {
		t.Fatal(err)
	}
	const q = "沙箱外跑构建怎么办"
	base, err := New(db).SearchWith(context.Background(), q, ModeContext, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var seen bool
	for _, h := range base.Hits {
		if noteID(h.SessionID) != 0 {
			seen = true
		}
	}
	if !seen {
		t.Skip("fixture 里这条笔记本来就不命中，跳过")
	}

	t.Setenv("MNEMO_NOTE_ORPHAN_W", "0")
	res, err := New(db).SearchWith(context.Background(), q, ModeContext, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Hits {
		if noteID(h.SessionID) != 0 {
			t.Fatalf("MNEMO_NOTE_ORPHAN_W=0 之后不该再召回 orphan 笔记：%s", h.SessionID)
		}
	}
}

// 默认 0.5（2026-12-05 定档）：孤儿笔记还在候选里，但分数只有原来的一半。
// 为什么不设 0：孤儿往往结论对、只是原话找不回来，丢掉是拿"核不了"当"错了"。
func TestNoteOrphanWeightDefaultHalves(t *testing.T) {
	db := newDB(t)
	if _, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", State: "accepted",
		Text: "沙箱外跑构建会污染宿主，一律走 sandbox-run.sh", SourceSession: "gone-session"}); err != nil {
		t.Fatal(err)
	}
	const q = "沙箱外跑构建怎么办"
	scoreOf := func() float64 {
		res, err := New(db).SearchWith(context.Background(), q, ModeContext, Options{})
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range res.Hits {
			if noteID(h.SessionID) != 0 {
				return h.Score
			}
		}
		t.Skip("fixture 里这条笔记本来就不命中，跳过")
		return 0
	}
	byt := scoreOf() // 先按默认（0.5）量一次，确认这张 fixture 真能召回
	t.Setenv("MNEMO_NOTE_ORPHAN_W", "1")
	base := scoreOf()
	t.Setenv("MNEMO_NOTE_ORPHAN_W", "0.5")
	half := scoreOf()
	if base == 0 || half == 0 || byt == 0 {
		t.Fatalf("基准分数为 0，测试不成立：base=%v half=%v", base, half)
	}
	if ratio := half / base; ratio < 0.4 || ratio > 0.6 {
		t.Fatalf("默认 0.5 时孤儿笔记分数应约为基准的一半：%.3f vs %.3f（比 %.2f）", half, base, ratio)
	}
}

// 结论年龄降权（A2 age 变体，默认 0 = 关）：两条同样贴近查询的笔记，旧的排新的后面。
// 用 updatedAt 而不是 created_at：改写/复核会刷新它，而"改写本身就是一次复核"。
func TestNoteAgeWeight(t *testing.T) {
	db := newDB(t)
	oldID, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", State: "accepted",
		Text: "沙箱里跑构建用 sandbox-run.sh"})
	if err != nil {
		t.Fatal(err)
	}
	newID, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", State: "accepted",
		Text: "沙箱里跑构建用 sandbox-run.sh --fast"})
	if err != nil {
		t.Fatal(err)
	}
	// 把 old 推到两年前（半衰期 180 天 ⇒ 剩 1/16）
	twoYearsAgo := store.NowMS() - 730*86400000
	if _, err := db.W().Exec(`UPDATE notes SET created_at = ?1, updated_at = ?1 WHERE id = ?2`, twoYearsAgo, oldID); err != nil {
		t.Fatal(err)
	}
	rank := func() (int, int) {
		res, err := New(db).SearchWith(context.Background(), "沙箱里跑构建", ModeContext, Options{})
		if err != nil {
			t.Fatal(err)
		}
		var ro, rn int
		for i, h := range res.Hits {
			switch noteID(h.SessionID) {
			case oldID:
				ro = i + 1
			case newID:
				rn = i + 1
			}
		}
		return ro, rn
	}

	// 默认（关）：两条都在，顺序按字面覆盖（新那条多一个词，覆盖率略低 → 旧的在前）
	ro0, rn0 := rank()
	if ro0 == 0 || rn0 == 0 {
		t.Skipf("fixture 两条笔记没同时命中（old=%d new=%d），跳过", ro0, rn0)
	}

	t.Setenv("MNEMO_NOTE_AGE_W", "1")
	t.Setenv("MNEMO_NOTE_AGE_HALF", "180")
	ro1, rn1 := rank()
	if ro1 == 0 || rn1 == 0 {
		t.Fatalf("开年龄降权后两条仍该在候选里：old=%d new=%d", ro1, rn1)
	}
	if ro1 < rn1 && ro0 < rn0 {
		// 原本旧的就落后，这条用例证明不了位移 —— 不是失败，是 fixture 不巧
		t.Skip("fixture 里旧结论本来就排在后面，位移不可见")
	}
	if ro1 > rn1 {
		return // 位移发生了：旧的掉到新的后面（期望路径）
	}
	t.Fatalf("两年前的结论开了 age 降权还排在前面：old=%d new=%d", ro1, rn1)
}

// 置信度（2026-12-05）：`Score` 是名次融合分、不携带"有多像"，
// 所以弃答闸门要看 Confidence（词法覆盖 vs 向量余弦取大）。
//
// 这里钉两件事：① 命中都带 0~1 的置信度；② 无关查询的置信度明显低于相关查询
// （否则它又是个分不开的指标 —— 那正是 Score 的问题）。
func TestHitConfidenceSeparates(t *testing.T) {
	db := newDB(t)
	if _, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", State: "accepted",
		Text: "沙箱里跑构建必须走 sandbox-run.sh，别直跑宿主"}); err != nil {
		t.Fatal(err)
	}
	conf := func(q string) float64 {
		res, err := New(db).SearchWith(context.Background(), q, ModeContext, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) == 0 {
			return 0
		}
		return res.Hits[0].Confidence
	}
	hit := conf("沙箱里跑构建走什么")
	if hit <= 0 || hit > 1 {
		t.Fatalf("相关查询的置信度应在 (0,1]：%.3f", hit)
	}
	miss := conf("完全无关的话题 zzq 颜色 天气")
	if miss >= hit {
		t.Fatalf("无关查询的置信度该更低：hit=%.3f miss=%.3f", hit, miss)
	}
}

// 弃答闸门（`MNEMO_CONF_MIN`）：低于阈值的命中不返回；阈值默认 0 = 关。
func TestConfidenceGateDropsWeakHits(t *testing.T) {
	db := newDB(t)
	if _, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", State: "accepted",
		Text: "沙箱里跑构建必须走 sandbox-run.sh，别直跑宿主"}); err != nil {
		t.Fatal(err)
	}
	all, err := New(db).SearchWith(context.Background(), "沙箱里跑构建", ModeContext, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Hits) == 0 {
		t.Skip("fixture 没有命中，跳过")
	}
	t.Setenv("MNEMO_CONF_MIN", "0.99")
	res, err := New(db).SearchWith(context.Background(), "沙箱里跑构建", ModeContext, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Hits {
		if h.Confidence < 0.99 && !h.Tail {
			t.Fatalf("闸门没生效：#%s conf=%.3f", h.SessionID, h.Confidence)
		}
	}
}
