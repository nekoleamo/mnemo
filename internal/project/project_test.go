package project

import (
	"os"
	"path/filepath"
	"testing"
)

// TestNormalize 三份历史实现（cmd / retrieve / expose）各自的用例全部并到一处。
// 任何一条变了都会让笔记/页/模板问的项目键对不上，所以逐条钉住。
func TestNormalize(t *testing.T) {
	cases := []struct{ in, want string }{
		// 普通路径（两种分隔符、带尾分隔符）
		{"/Users/x/Documents/Working/mnemo", "mnemo"},
		{"/Users/x/Documents/Working/mnemo/", "mnemo"},
		{`C:\Users\x\Documents\Working\mnemo`, "mnemo"},
		{`C:\Users\x\Documents\Working\mnemo\`, "mnemo"},
		{`C:/Users/x/Documents/Working/mnemo`, "mnemo"},
		{"mnemo", "mnemo"},
		{"", ""},
		{"   ", ""},
		// 全局标记原样返回（调用方靠它判断"没有项目维度"）
		{"*", "*"},
		// claude 的 projects 目录名：压平路径取最后两段
		{"-Users-x-Documents-Working-mnemo", "Working-mnemo"},
		{`-C-Users-x-Documents-Working-mnemo`, "Working-mnemo"},
	}
	for _, c := range cases {
		if got := Normalize(c.in); got != c.want {
			t.Fatalf("Normalize(%q) = %q, 期望 %q", c.in, got, c.want)
		}
	}
}

// TestNormalizeHomeIsGlobal 家目录本身（及其 basename）算"没有项目维度"。
// 有些 harness 只存用户名、有些把会话建在家目录里 —— 两种都当成"随便哪个项目都能用"。
func TestNormalizeHomeIsGlobal(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("取不到 home")
	}
	if got := Normalize(home); got != All {
		t.Fatalf("Normalize(home) = %q, 期望 %q", got, All)
	}
	if got := Normalize(home + "/"); got != All {
		t.Fatalf("Normalize(home+/) = %q, 期望 %q", got, All)
	}
	if got := Normalize(base(home)); got != All {
		t.Fatalf("Normalize(base(home)) = %q, 期望 %q", got, All)
	}
	if got := Normalize(filepath.Join(home, "proj")); got != "proj" {
		t.Fatalf("家目录下的子目录应该算项目名，得到 %q", got)
	}
}

func base(p string) string { return filepath.Base(p) }
