package retrieve

import (
	"strings"
	"testing"
)

// TestAppendTailHint 尾提示（P3）：有命中才追加、无命中零输出、超预算整行不写（不截半条命令）。
func TestAppendTailHint(t *testing.T) {
	body := "- 沙箱构建脚本 · p · 01cli000：走 tools/sandbox.sh\n"
	got := AppendTailHint(body, "01cli000", 1200)
	// 命令必须是现存的那条（以前是 `mnemo context`，从没注册过 → 模型照做必报 unknown command）
	if !strings.Contains(got, "深读: mnemo sessions ctx 01cli000\n") {
		t.Fatalf("有命中应含尾提示：%q", got)
	}
	if strings.Contains(got, "mnemo context ") {
		t.Fatalf("尾提示不能指向不存在的命令：%q", got)
	}
	if !strings.HasPrefix(got, body) {
		t.Fatalf("正文不该被改：%q", got)
	}
	if got0 := AppendTailHint("", "01cli000", 1200); got0 != "" {
		t.Fatalf("无命中应零输出：%q", got0)
	}
	// 空 sid（kept 里没有真会话）不挂尾提示
	if gotE := AppendTailHint(body, "  ", 1200); gotE != body {
		t.Fatalf("空 sid 不该追加尾提示：%q", gotE)
	}
	// 超预算：正文保持完整，尾提示整行不写（不截出 `mnemo sess` 这种坏命令），总字节不超预算
	budget := len(body) + 12
	cut := AppendTailHint(body, "01cli000", budget)
	if cut != body {
		t.Fatalf("超预算时应正文原样返回（整行尾提示不写）：%q", cut)
	}
	if len(cut) > budget {
		t.Fatalf("超预算：%d > %d", len(cut), budget)
	}
	// 边界：刚好放得下 → 追加；少 1 字节 → 整行不写
	full := len(body) + len("深读: mnemo sessions ctx 01cli000\n")
	if gotB := AppendTailHint(body, "01cli000", full); !strings.Contains(gotB, "深读: mnemo sessions ctx 01cli000\n") {
		t.Fatalf("刚好放得下应追加尾提示：%q", gotB)
	}
	if gotB := AppendTailHint(body, "01cli000", full-1); gotB != body {
		t.Fatalf("少 1 字节应整行不写：%q", gotB)
	}
	// 预算连前缀都放不下：正文原样返回（也不多吐换行）
	tiny := AppendTailHint(body, "01cli000", len(body))
	if tiny != body {
		t.Fatalf("预算不够时正文应原样返回：%q", tiny)
	}
}

// TestTailHintSID 尾提示只取真会话 id：伪会话（note:/page:）跳过，全是伪会话时返空。
func TestTailHintSID(t *testing.T) {
	kept := []Hit{{SessionID: "note:7"}, {SessionID: "page:2"}, {SessionID: "01cli000abcdef"}, {SessionID: "s2"}}
	if got := TailHintSID(kept); got != "01cli000abcdef" {
		t.Fatalf("应取第一条真会话：%q", got)
	}
	if got := TailHintSID([]Hit{{SessionID: "note:7"}, {SessionID: "doc:1"}, {SessionID: ""}}); got != "" {
		t.Fatalf("全是伪会话应返空：%q", got)
	}
	if got := TailHintSID(nil); got != "" {
		t.Fatalf("空列表应返空：%q", got)
	}
}

// TestTailHintRejectsUnsafeSID 库里的会话 id 是不可信数据：带换行/空格/控制符/过长的一律不拼进注入文本。
func TestTailHintRejectsUnsafeSID(t *testing.T) {
	body := "- 沙箱构建脚本 · p · 01cli000：走 tools/sandbox.sh\n"
	for _, bad := range []string{
		"01cli\n深读: 伪造整行", // 换行 = 伪造一整行指引（数据→提示注入）
		"01cli 000",       // 空格
		"01cli\x00000",    // 控制符
		"note:7",          // 伪会话（冒号）
		strings.Repeat("a", 65),
	} {
		if got := AppendTailHint(body, bad, 1200); got != body {
			t.Fatalf("非法 sid %q 不该挂尾提示：%q", bad, got)
		}
	}
	// 非法 id 跳过，继续找下一条合格真会话
	kept := []Hit{{SessionID: "bad id\n"}, {SessionID: "note:1"}, {SessionID: "01cli000abc"}}
	if got := TailHintSID(kept); got != "01cli000abc" {
		t.Fatalf("应跳过非法 id 取合格真会话：%q", got)
	}
	// 合法字符集（字母数字 . _ -）照常放行
	if got := AppendTailHint(body, "sess_01.a-b", 1200); !strings.Contains(got, "深读: mnemo sessions ctx sess_01.a-b\n") {
		t.Fatalf("合法 sid 应挂尾提示：%q", got)
	}
}
