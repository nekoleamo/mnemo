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

// TestNormalizeRelativeHome v14/B0 的两个漏之一：**相对形态的家目录**。
//
// 库里真有 `Users/you`（无前导斜杠，cards 59 条）。旧逻辑取最后一段得到 `nekoleamo`，
// 于是它被当成"叫 nekoleamo 的项目"，永远匹配不上任何真实项目。
func TestNormalizeRelativeHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("取不到 home")
	}
	user := base(home)
	if got := Normalize("Users/" + user); got != All {
		t.Fatalf("Normalize(Users/%s) = %q，期望 %q（相对形态的家目录也是家目录）", user, got, All)
	}
	if got := Normalize("Users/" + user + "/proj"); got != "proj" {
		t.Fatalf("Normalize(Users/%s/proj) = %q，期望 proj", user, got)
	}
}

// TestSame 拼写变体算同一个项目（**只影响比较，不改存储形态**）。
//
// 为什么要它：同一个项目在不同人手里写成 `foo-proj` / `fooproj` / `foo_proj`，
// 而比较侧是精确匹配 → 项目偏向静默失效（不是报错，是"排序悄悄不生效"）。
func TestSame(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"foo-proj", "fooproj", true},
		{"foo_proj", "foo-proj", true},
		{"Foo-Proj", "fooproj", true},
		{"/Users/x/Documents/Working/foo-proj", "fooproj", true},
		{"foo-proj", "barproj", false},
		{"*", "fooproj", false},
	}
	for _, c := range cases {
		if got := Same(c.a, c.b); got != c.want {
			t.Fatalf("Same(%q,%q) = %v，期望 %v", c.a, c.b, got, c.want)
		}
	}
	// 存储形态不受影响：Same 只比较，Normalize 也不会把连字符去掉
	if got := Normalize("/w/foo-proj"); got != "foo-proj" {
		t.Fatalf("Normalize 不该改拼写形态，得到 %q", got)
	}
}
