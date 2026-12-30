package expose

import (
	"context"
	"strings"
	"testing"
)

// TestRememberKilledNotAttributedToBase 被 `MNEMO_CAP_MCP_REMEMBER=0` 关掉的 remember
// 不能说成「只在 pro 档可用」：那样用户照提示切 pro 还是一场空
// （2026-12-30 审查 · 同类 cap-kill-misattributed-to-base）。
func TestRememberKilledNotAttributedToBase(t *testing.T) {
	db := seedDB(t) // seedDB 里已 clearCapEnv
	s := New(db)
	t.Setenv("MNEMO_SESSION", "01aaaabbbb-cccc-dddd-eeee-ffff00001111")
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_CAP_MCP_REMEMBER", "0")
	_, err := s.Call(context.Background(), "remember", "被总开关关掉时不该归因 base 档", false)
	if err == nil {
		t.Fatal("总开关关掉时 remember 应拒绝")
	}
	if !strings.Contains(err.Error(), "MNEMO_CAP_MCP_REMEMBER") {
		t.Fatalf("应指明是能力总开关关掉的：%v", err)
	}
	if strings.Contains(err.Error(), "base 档") || strings.Contains(err.Error(), "只在 pro 档可用") {
		t.Fatalf("被总开关关掉时不该归因 pro/base 档：%v", err)
	}
	// 没关总开关（base 档）仍必须是原来的 pro 档提示
	t.Setenv("MNEMO_CAP_MCP_REMEMBER", "")
	if _, err := s.Call(context.Background(), "remember", "base 档不该写进去", false); err == nil ||
		!strings.Contains(err.Error(), "base 档") {
		t.Fatalf("base 档仍应报 base 档提示：%v", err)
	}
}
