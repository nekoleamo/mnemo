package retrieve

import (
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestDecayAnchorMS P2 时间衰减锚点口径：
//   - 默认 updated_at（历史口径，verified_at 再新也不看）
//   - verified_at 模式优先上次核验时间（比 updated_at 新/旧都按它算）
//   - 未核验（verified_at = 0）回退 updated_at，不能把没核验过的当成"很久以前核验过"
func TestDecayAnchorMS(t *testing.T) {
	n := store.Note{UpdatedAt: 1_000, VerifiedAt: 5_000}
	if got := decayAnchorMS(n, "updated_at"); got != 1_000 {
		t.Fatalf("默认锚点应为 updated_at，得到 %d", got)
	}
	if got := decayAnchorMS(n, "verified_at"); got != 5_000 {
		t.Fatalf("verified_at 模式应优先 verified_at，得到 %d", got)
	}
	// 核验时间比 updated_at 旧（只是复核过但没改写）：仍按 verified_at
	if got := decayAnchorMS(store.Note{UpdatedAt: 5_000, VerifiedAt: 2_000}, "verified_at"); got != 2_000 {
		t.Fatalf("verified_at 应该优先于 updated_at，得到 %d", got)
	}
	// 未核验回退 updated_at
	if got := decayAnchorMS(store.Note{UpdatedAt: 3_000, VerifiedAt: 0}, "verified_at"); got != 3_000 {
		t.Fatalf("verified_at=0 应回退 updated_at，得到 %d", got)
	}
}

// TestDecayAnchorKnobDefault 默认值必须是 updated_at 且默认关（MNEMO_NOTE_AGE_W=0）：
// 新旋钮不能悄悄改掉现有排序。
func TestDecayAnchorKnobDefault(t *testing.T) {
	if decayAnchorMS(store.Note{UpdatedAt: 7, VerifiedAt: 9}, envStr("MNEMO_DECAY_ANCHOR", "updated_at")) != 7 {
		t.Fatal("默认没走 updated_at 口径")
	}
	if envFloat("MNEMO_NOTE_AGE_W", 0) != 0 {
		t.Fatal("时间衰减默认必须关（AGE_W=0）")
	}
}
