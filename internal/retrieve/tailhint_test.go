package retrieve

import (
	"strings"
	"testing"
)

// TestAppendTailHint 尾提示（P3）：有命中才追加、无命中零输出、超预算截断尾提示不截正文。
func TestAppendTailHint(t *testing.T) {
	body := "- 沙箱构建脚本 · p · 01cli000：走 tools/sandbox.sh\n"
	got := AppendTailHint(body, "01cli000", 1200)
	if !strings.Contains(got, "深读: mnemo context 01cli000\n") {
		t.Fatalf("有命中应含尾提示：%q", got)
	}
	if !strings.HasPrefix(got, body) {
		t.Fatalf("正文不该被改：%q", got)
	}
	if got0 := AppendTailHint("", "01cli000", 1200); got0 != "" {
		t.Fatalf("无命中应零输出：%q", got0)
	}
	// 超预算：正文保持完整，尾提示被截断，总字节不超过预算
	budget := len(body) + 12
	cut := AppendTailHint(body, "01cli000", budget)
	if !strings.HasPrefix(cut, body) {
		t.Fatalf("超预算时应保正文完整：%q", cut)
	}
	if len(cut) > budget {
		t.Fatalf("超预算：%d > %d", len(cut), budget)
	}
	if strings.Contains(cut, "深读: mnemo context 01cli000\n") {
		t.Fatalf("超预算时尾提示应被截断：%q", cut)
	}
	// 预算连前缀都放不下：正文原样返回（也不多吐换行）
	tiny := AppendTailHint(body, "01cli000", len(body))
	if tiny != body {
		t.Fatalf("预算不够时正文应原样返回：%q", tiny)
	}
}
