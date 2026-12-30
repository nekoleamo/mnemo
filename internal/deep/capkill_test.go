package deep

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// TestReadyKilledNotAttributedToPro 被 `MNEMO_CAP_DEEP_RERANK=0` 关掉的 deep，
// 不能报「deep 需要 pro 档」——被总开关关掉时切 pro 也不生效
// （2026-12-30 审查 · 同类 cap-kill-misattributed-to-base）。
func TestReadyKilledNotAttributedToPro(t *testing.T) {
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
	t.Setenv("MNEMO_TIER", "") // 别让宿主环境变量的 pro 把 base 档抬上去
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 没关总开关（base 档）：仍是原来的 pro 档提示
	if _, err := Ready(db); err == nil || !strings.Contains(err.Error(), "需要 pro 档") {
		t.Fatalf("base 档应报「deep 需要 pro 档」：%v", err)
	}
	t.Setenv("MNEMO_CAP_DEEP_RERANK", "0")
	_, err = Ready(db)
	if err == nil {
		t.Fatal("总开关关掉时 Ready 应报错")
	}
	if !strings.Contains(err.Error(), "MNEMO_CAP_DEEP_RERANK") {
		t.Fatalf("应指明是能力总开关关掉的：%v", err)
	}
	if strings.Contains(err.Error(), "需要 pro 档") {
		t.Fatalf("被总开关关掉时不该归因 pro 档：%v", err)
	}
}
