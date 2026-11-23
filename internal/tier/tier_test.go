package tier

import (
	"os"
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

// TestBaseHasNoModelCapability base 档里**一项需要模型的能力都不能有**。
func TestBaseHasNoModelCapability(t *testing.T) {
	for _, c := range For(Base) {
		if c.Kind.NeedsModel() {
			t.Fatalf("base 档混进了需要模型的能力：%s（%s/%s）", c.Key, c.Name, c.Kind)
		}
		if !Allows(Base, c.Key) {
			t.Fatalf("%s 是零模型能力，base 档必须允许", c.Key)
		}
	}
}

// TestModelCapsAreOptIn 需要模型的能力必须 Default=false（pro 也不许默认偷偷调模型）。
func TestModelCapsAreOptIn(t *testing.T) {
	for _, c := range ModelCaps() {
		if c.Default {
			t.Fatalf("%s 是需要模型的能力，不能默认启用（调用要显式）", c.Key)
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
	seen := map[string]bool{}
	for _, c := range All {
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
