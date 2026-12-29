package tier

import (
	"os"
	"strings"
	"testing"
)

// TestProIsSupersetOfBase 架构铁律：pro 档**不允许**缺少任何零模型能力。
//
// 这条守的是 2026-11-24 的架构调整：所有零模型能力并入 base，pro 只额外加需要模型的能力。
// 如果哪天有人为了"简化"把某个零模型通道挪到 pro，这条会红。
func TestProIsSupersetOfBase(t *testing.T) {
	base := map[string]bool{}
	for _, c := range For(Base) {
		base[c.Key] = true
	}
	for _, c := range For(Pro) {
		delete(base, c.Key)
	}
	if len(base) > 0 {
		t.Fatalf("pro 档缺少 base 的零模型能力：%v（pro 必须是 base 的超集）", base)
	}
}

// clearCapEnv 隔离 MNEMO_CAP_* 总开关：外部环境（做消融时导出的 `MNEMO_CAP_<KEY>=0`）会让
// Allows 全部返回 false，下面断言「档位 × 能力表」的用例就会假失败。
func clearCapEnv(t *testing.T) {
	t.Helper()
	for _, c := range all {
		t.Setenv(KillSwitchEnv(c.Key), "")
	}
}

// TestBaseHasNoModelCapability base 档里**一项需要模型的能力都不能有**。
func TestBaseHasNoModelCapability(t *testing.T) {
	clearCapEnv(t)
	for _, c := range For(Base) {
		if c.Kind.NeedsModel() {
			t.Fatalf("base 档混进了需要模型的能力：%s（%s/%s）", c.Key, c.Name, c.Kind)
		}
		if !Allows(Base, c.Key) {
			t.Fatalf("%s 是零模型能力，base 档必须允许", c.Key)
		}
	}
}

// TestProOnlyCapIsNotModel Gate=pro 的能力不许冒充"要模型"。
//
// 守的是 mcp-remember 那个历史包袱：2026-12-04 之前它写 Kind=ModelOffline 来借闸门，
// 于是 `model on/off` 对它没意义、GUI 的 needs_model 是假话。Kind 与 Gate 分开之后，
// "要不要 pro"与"要不要模型"是两个问题，不许再互相冒充。
func TestProOnlyCapIsNotModel(t *testing.T) {
	clearCapEnv(t)
	var found bool
	for _, c := range all {
		if c.Gate != GatePro {
			continue
		}
		found = true
		if c.Kind.NeedsModel() {
			t.Fatalf("%s 同时写了 Gate=pro 与要模型的 Kind：只写 Kind 就够了，两处都给会让人以为是两回事", c.Key)
		}
		if Allows(Base, c.Key) {
			t.Fatalf("%s 是 Gate=pro，base 档不该允许", c.Key)
		}
		if !Allows(Pro, c.Key) {
			t.Fatalf("%s 是 Gate=pro，pro 档应该允许", c.Key)
		}
		if c.Default {
			t.Fatalf("%s 默认开着？pro 独占能力一律 opt-in", c.Key)
		}
	}
	if !found {
		t.Fatal("没有任何 Gate=pro 的能力？mcp-remember 应该是（这条用例的存在就是为了它）")
	}
}

// TestModelCapsAreOptIn 需要模型的能力必须 Default=false（pro 也不许默认偷偷调模型）。
func TestModelCapsAreOptIn(t *testing.T) {
	clearCapEnv(t)
	for _, c := range ModelCaps() {
		if c.Default {
			// 例外必须登记理由（defaultOnModelCaps）；没登记的默认开 = 偷偷花钱
			if why, ok := defaultOnModelCaps[c.Key]; !ok || why == "" {
				t.Fatalf("%s 是需要模型的能力，默认启用要登记理由（defaultOnModelCaps）", c.Key)
			}
		}
		if Allows(Base, c.Key) {
			t.Fatalf("%s 需要模型，base 档不该允许", c.Key)
		}
		if !Allows(Pro, c.Key) {
			t.Fatalf("%s 需要模型，pro 档应该允许", c.Key)
		}
	}
}

// TestRegistryIntegrity 能力表本身的自洽性：key 唯一、都有名字、登记了模型与否。
func TestRegistryIntegrity(t *testing.T) {
	clearCapEnv(t)
	seen := map[string]bool{}
	for _, c := range all {
		if c.Key == "" || c.Name == "" {
			t.Fatalf("能力必须有 Key 与 Name：%+v", c)
		}
		if seen[c.Key] {
			t.Fatalf("能力 key 重复：%s", c.Key)
		}
		seen[c.Key] = true
		switch c.Kind {
		case Lexical, Derived, Imported, Model, ModelOffline:
		default:
			t.Fatalf("%s 的 Kind 没登记：%q", c.Key, c.Kind)
		}
	}
	// 未登记 = 不许用（宁可少做，不可悄悄加一条模型路径）
	if Allows(Pro, "一种还没登记的通道") {
		t.Fatal("未登记的能力不该被允许")
	}
}

// TestResolveEnvOverridesDB MNEMO_TIER 临时覆盖库里的档位，且不改库。
func TestResolveEnvOverridesDB(t *testing.T) {
	t.Setenv("MNEMO_TIER", "")
	if got := Resolve("pro"); got != Pro {
		t.Fatalf("无 env 时跟随库：%q", got)
	}
	t.Setenv("MNEMO_TIER", "pro")
	if got := Resolve("base"); got != Pro {
		t.Fatalf("env 应压过库：%q", got)
	}
	t.Setenv("MNEMO_TIER", "base")
	if got := Resolve("pro"); got != Base {
		t.Fatalf("env 应压过库：%q", got)
	}
	t.Setenv("MNEMO_TIER", "乱写")
	if got := Resolve("pro"); got != Pro {
		t.Fatalf("env 非法时回落到库：%q", got)
	}
	os.Unsetenv("MNEMO_TIER")
	if got := Resolve(""); got != Base {
		t.Fatalf("空库档位应回落 base：%q", got)
	}
	if got := Resolve("乱写"); got != Base {
		t.Fatalf("非法库档位应回落 base：%q", got)
	}
}

// TestAllReturnsCopy 能力表对外只给副本：改到它不许影响真相。
//
// 为什么钉：`All` 曾经是导出变量，任何包（尤其是测试）都能 append 一条能力，
// 于是后面的用例看到的是一个"多了一条"的世界 —— 表是唯一事实源，事实源不许被调用方改写。
func TestAllReturnsCopy(t *testing.T) {
	before := len(All())
	got := All()
	got[0].Key = "被篡改"
	_ = append(got, Capability{Key: "伪造能力", Name: "x", Kind: Lexical}) // 结果刻意丢掉：要证的就是"append 不回流"
	if All()[0].Key == "被篡改" {
		t.Fatal("改 All() 的返回值影响到了能力表本体")
	}
	if len(All()) != before {
		t.Fatal("append 到了 All() 的返回值却改到了能力表长度")
	}
	if _, ok := Lookup("伪造能力"); ok {
		t.Fatal("伪造能力不该被 Lookup 查到")
	}
}

// TestKillSwitch 总开关的语义：只有 0/off/false 是"关"，其它值不强制开。
func TestKillSwitch(t *testing.T) {
	for _, off := range []string{"0", "off", "OFF", "false", " 0 "} {
		t.Setenv(KillSwitchEnv("notes"), off)
		if !Killed("notes") {
			t.Fatalf("%s=%q 应判为关", KillSwitchEnv("notes"), off)
		}
		if Allows(Base, "notes") || Allows(Pro, "notes") {
			t.Fatalf("被总开关关掉的能力不该在任何档位可用（%q）", off)
		}
	}
	// 1 不强制开：默认关的纪律不能被一个环境变量绕过
	t.Setenv(KillSwitchEnv("notes"), "1")
	if Killed("notes") {
		t.Fatal("=1 不该判为关")
	}
	t.Setenv(KillSwitchEnv("note-refine"), "1")
	if Allows(Base, "note-refine") {
		t.Fatal("MNEMO_CAP_NOTE_REFINE=1 不该让 base 档能用模型能力")
	}
	if KillSwitchEnv("note-contradict") != "MNEMO_CAP_NOTE_CONTRADICT" {
		t.Fatalf("键名转换不对：%s", KillSwitchEnv("note-contradict"))
	}
}

// TestApplyKillSwitchesOnlyBaseCaps 预扫描只动零模型能力。
//
// 为什么：pro 能力的关闭走 Allows（那里看得见 Killed），而把它们的旋钮置 0 有反噬 ——
// `MNEMO_RERANK_URL=0` 会被当成一个地址，重排通道反而"开着"。
func TestApplyKillSwitchesOnlyBaseCaps(t *testing.T) {
	t.Setenv(KillSwitchEnv("notes"), "0")
	t.Setenv(KillSwitchEnv("vector-embed"), "0")
	set := map[string]string{}
	applied := ApplyKillSwitches(func(k, v string) error { set[k] = v; return nil })
	var sawNotes, sawVector bool
	for _, a := range applied {
		switch a.Key {
		case "notes":
			sawNotes = true
			if len(a.Env) == 0 {
				t.Fatal("notes 应该声明了旋钮，否则关不掉")
			}
			for _, e := range a.Env {
				if set[e] != "0" {
					t.Fatalf("notes 的旋钮 %s 没被置 0", e)
				}
			}
		case "vector-embed":
			sawVector = true
		}
	}
	if !sawNotes {
		t.Fatal("notes 被关了却没出现在返回里")
	}
	if sawVector {
		t.Fatal("vector-embed 是 pro 能力，不该走预扫描置 0")
	}
	for k := range set {
		if k == "MNEMO_RERANK_URL" || strings.HasPrefix(k, "MNEMO_VECTOR") {
			t.Fatalf("pro 能力的旋钮 %s 不该被置 0", k)
		}
	}
}
