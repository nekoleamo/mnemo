package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// TestTierGateBlocksModelCaps base 档下"要模型的能力"必须被拦下，且提示里给得出下一步。
//
// 这是架构调整（2026-11-24：零模型能力全归 base，pro 只留需要模型的能力）的守卫：
// 拦住的意义不是"少做一件事"，而是**"base 档不调模型"这句承诺必须能被执行层证明**。
func TestTierGateBlocksModelCaps(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.Tier() != "base" {
		t.Fatalf("新库默认档位应是 base，得到 %q", db.Tier())
	}

	// base：需要模型的能力一条都不许过
	for _, c := range tier.ModelCaps() {
		err := requireTierFor(db, c.Key)
		if err == nil {
			t.Fatalf("base 档不该允许 %s（%s）", c.Key, c.Name)
		}
		if !strings.Contains(err.Error(), "需要模型") || !strings.Contains(err.Error(), "--tier pro") {
			t.Fatalf("拦截信息要给出下一步，得到：%v", err)
		}
	}
	// base：零模型的都放行
	for _, c := range tier.For(tier.Base) {
		if err := requireTierFor(db, c.Key); err != nil {
			t.Fatalf("base 档应允许零模型能力 %s：%v", c.Key, err)
		}
	}
	// 未登记的能力一律拒绝（避免"悄悄加一条模型路径"）
	if err := requireTierFor(db, "没登记的能力"); err == nil {
		t.Fatal("未登记能力应该被拒绝")
	}

	// 切到 pro：模型能力全部放行
	if err := db.SetTier("pro"); err != nil {
		t.Fatal(err)
	}
	for _, c := range tier.ModelCaps() {
		if err := requireTierFor(db, c.Key); err != nil {
			t.Fatalf("pro 档应允许 %s：%v", c.Key, err)
		}
	}
	// 切回 base 之后立即失效（不留缓存）
	if err := db.SetTier("base"); err != nil {
		t.Fatal(err)
	}
	if err := requireTierFor(db, "vector-build"); err == nil {
		t.Fatal("切回 base 后 vector-build 应再次被拦")
	}
}

// TestTierGateEnvOverride MNEMO_TIER=pro 可以临时放开，且不改库里的档位。
func TestTierGateEnvOverride(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("MNEMO_TIER", "pro")
	if err := requireTierFor(db, "vector-build"); err != nil {
		t.Fatalf("env 应临时放开：%v", err)
	}
	if db.Tier() != "base" {
		t.Fatalf("env 覆盖不该改库里的档位，得到 %q", db.Tier())
	}
}

// TestVectorBuildRefusedOnBase base 档 `vector build` 必须在**连网之前**就失败。
//
// 用不可达地址证明"没有发请求"：如果它先去连服务，报错会是连接错误而不是档位错误。
func TestVectorBuildRefusedOnBase(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	t.Setenv("MNEMO_EMBED_URL", "http://127.0.0.1:1") // 不可达：真去连就会报 connect refused
	out, err := runCLI(t, "vector", "build", "--db", dbPath, "--limit", "1")
	if err == nil {
		t.Fatalf("base 档 vector build 应被拒绝，输出：%s", out)
	}
	if !strings.Contains(err.Error(), "需要模型") {
		t.Fatalf("应报档位错误（而不是连接错误），得到：%v", err)
	}
}
