package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 排除表一键补的判据（2026-12-01：本轮两次漏掉污染会话，每次都是"发现数字不对 → 手翻库 → 手编辑"）。
//
// 守三件事：
//  1. "多余会话" = 命中里扣掉真值自己（真值是笔记/页/文档或没有真值时全算）；
//  2. 追加只写新的、写的是 8 位短 id（与既有排除表风格一致、前缀匹配照样有效）；
//  3. 追加前先备份 —— golden 集与排除表是评测口径的唯一记录。
func TestExcludeCandidates(t *testing.T) {
	got := excludeCandidates(VerifyCase{
		Expect:  "01a00005-aaaa-bbbb-cccc-dddd00000005",
		Matched: []string{"01a00005-aaaa-bbbb-cccc-dddd00000005", "01a000c1-aaaa-bbbb-cccc-dddd000000c1"},
	})
	if len(got) != 1 || got[0] != "01a000c1-aaaa-bbbb-cccc-dddd000000c1" {
		t.Fatalf("真值自己必须扣掉：%v", got)
	}
	// 真值是笔记 → 会话层命中的每一个都算候选（笔记题不该在会话正文里出现）
	got = excludeCandidates(VerifyCase{Expect: "note:12", Matched: []string{"01a000c1-aaaa-bbbb-cccc-dddd000000c1"}})
	if len(got) != 1 {
		t.Fatalf("伪会话真值时应全算：%v", got)
	}
	// 没有真值（负例集）→ 全算
	got = excludeCandidates(VerifyCase{Matched: []string{"s1", "s2"}})
	if len(got) != 2 {
		t.Fatalf("无真值时应全算：%v", got)
	}
}

func TestAppendExcludeFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "exclude-sessions.txt")
	old := "# 出题会话\n01a00005\n"
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	added, err := appendExcludeFile(path, []string{
		"01a00005-aaaa-bbbb-cccc-dddd00000005", // 已在表里（前缀命中，别重复写）
		"01a000c1-aaaa-bbbb-cccc-dddd000000c1", // 新会话
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 1 || added[0] != "01a000c1-aaaa-bbbb-cccc-dddd000000c1" {
		t.Fatalf("应只追加 1 个新会话：%v", added)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(body), old) {
		t.Fatalf("原内容必须原样保留：\n%s", body)
	}
	if !strings.Contains(string(body), "01a000c1  # bench verify ") {
		t.Fatalf("应是 8 位短 id + 出处：\n%s", body)
	}
	if bak, err := os.ReadFile(path + ".bak"); err != nil || string(bak) != old {
		t.Fatalf("改前必须备份：%v %q", err, bak)
	}
	// 再追加同一批 → 无事可做
	again, err := appendExcludeFile(path, []string{"01a000c1-aaaa-bbbb-cccc-dddd000000c1"})
	if err != nil || len(again) != 0 {
		t.Fatalf("重复追加应为空操作：%v %v", again, err)
	}
}
