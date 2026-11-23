package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSkillInstallIdempotent 装一次 + 再装一次：不重复写，版本标记在。
func TestSkillInstallIdempotent(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installSkill(os.Stdout, home, false, false); err != nil {
		t.Fatalf("install: %v", err)
	}
	target := filepath.Join(home, ".pi", "agent", "skills", "05-infra", "mnemo", "SKILL.md")
	b, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("技能没写出来: %v", err)
	}
	if !strings.Contains(string(b), skillVersion) {
		t.Fatalf("缺版本标记 %q", skillVersion)
	}
	// frontmatter 必须在最前面（技能加载器按它解析 name/description）
	if !strings.HasPrefix(string(b), "---\nname: mnemo\n") {
		t.Fatalf("frontmatter 形状不对：%.80q", string(b))
	}
	st1, _ := os.Stat(target)
	if err := installSkill(os.Stdout, home, false, false); err != nil {
		t.Fatalf("install2: %v", err)
	}
	if st2, _ := os.Stat(target); st1.ModTime() != st2.ModTime() {
		t.Fatal("同版本重复装不该重写文件")
	}
}

// TestSkillKeepsUserEdited 用户改过的（无版本标记）不覆盖，只提示。
func TestSkillKeepsUserEdited(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".claude", "skills", "mnemo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "SKILL.md")
	mine := "---\nname: mnemo\ndescription: 我自己改的\n---\n\n自留版\n"
	if err := os.WriteFile(target, []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installSkill(os.Stdout, home, false, false); err != nil {
		t.Fatalf("install: %v", err)
	}
	b, _ := os.ReadFile(target)
	if string(b) != mine {
		t.Fatal("用户改过的技能被覆盖了")
	}
	// --force 才覆盖
	if err := installSkill(os.Stdout, home, false, true); err != nil {
		t.Fatalf("install force: %v", err)
	}
	b, _ = os.ReadFile(target)
	if !strings.Contains(string(b), skillVersion) {
		t.Fatal("--force 时应该换成随二进制发布的版本")
	}
}

// TestSkillSkipWithoutHarness 都没装就不创建任何目录。
func TestSkillSkipWithoutHarness(t *testing.T) {
	home := t.TempDir()
	if err := installSkill(os.Stdout, home, false, false); err != nil {
		t.Fatalf("install: %v", err)
	}
	entries, _ := os.ReadDir(home)
	if len(entries) != 0 {
		t.Fatalf("不该创建目录，实际：%v", entries)
	}
}

// TestSkillHasWhenToUse 技能正文必须写清"什么时候用/怎么问"——
// 它的全部价值就在这里，改写成纯功能列表等于没写。
func TestSkillHasWhenToUse(t *testing.T) {
	s := skillCopy()
	for _, want := range []string{"什么时候查", "reflect", "blame", "1~3 个具体词", "对照当前代码核验"} {
		if !strings.Contains(s, want) {
			t.Fatalf("技能正文缺 %q", want)
		}
	}
}

// TestSkillUpgradesOldMarker 带**旧版本标记**的文件是"生成文件的旧版"，应当升级；
// 没有标记的才是用户手改，必须保留。
//
// 为什么钉：2026-11-29 之前只判"含不含当前版本"，于是本机那份 v2 生成文件被当成
// "用户编辑"永远保留，doctor 一直 warn（它只是旧了，不是被改过）。
func TestSkillUpgradesOldMarker(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, ".pi", "agent", "skills", "05-infra", "mnemo", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	old := "---\nname: mnemo\n---\n\n旧版正文\n\n<!-- mnemo-skill-version: 2 -->\n"
	if err := os.WriteFile(target, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := installSkill(&buf, home, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "已从 v2 升级到 v3") {
		t.Fatalf("旧标记应升级：\n%s", buf.String())
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if skillMarkerVersion(string(got)) != skillVersionNum {
		t.Fatalf("升级后应是最新版本：%s", tailText(string(got), 80))
	}
	// 再跑一次：已是最新，不再重写
	buf.Reset()
	if err := installSkill(&buf, home, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "已是最新") {
		t.Fatalf("幂等：\n%s", buf.String())
	}
}
