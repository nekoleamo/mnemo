package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 排除表一键补的判据（2026-12-01：本轮两次漏掉污染会话，每次都是"发现数字不对 → 手翻库 → 手编辑"）。
//
// 守三件事：
//  1. "多余会话" = 命中里扣掉真值自己（真值是笔记/页/文档或没有真值时全算）；
//  2. 追加只写新的、写的是 8 位短 id（与既有排除表风格一致、前缀匹配照样有效）；
//  3. 追加前先备份 —— golden 集与排除表是评测口径的唯一记录。
func TestExcludeCandidates(t *testing.T) {
	got, _ := excludeCandidates(VerifyCase{
		Expect:  "01a00005-aaaa-bbbb-cccc-dddd00000005",
		Matched: []string{"01a00005-aaaa-bbbb-cccc-dddd00000005", "01a000c1-aaaa-bbbb-cccc-dddd000000c1"},
	}, nil)
	if len(got) != 1 || got[0] != "01a000c1-aaaa-bbbb-cccc-dddd000000c1" {
		t.Fatalf("真值自己必须扣掉：%v", got)
	}
	// 真值是笔记 → 会话层命中的每一个都算候选（笔记题不该在会话正文里出现）
	got, _ = excludeCandidates(VerifyCase{Expect: "note:12", Matched: []string{"01a000c1-aaaa-bbbb-cccc-dddd000000c1"}}, nil)
	if len(got) != 1 {
		t.Fatalf("伪会话真值时应全算：%v", got)
	}
	// 没有真值（负例集）→ 全算
	got, _ = excludeCandidates(VerifyCase{Matched: []string{"s1", "s2"}}, nil)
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
	baks, _ := filepath.Glob(path + ".bak-*")
	if len(baks) != 1 {
		t.Fatalf("改前必须备份（.bak-日期-时分）：%v", baks)
	}
	if bak, err := os.ReadFile(baks[0]); err != nil || string(bak) != old {
		t.Fatalf("改前必须备份：%v %q", err, bak)
	}
	// 再追加同一批 → 无事可做
	again, err := appendExcludeFile(path, []string{"01a000c1-aaaa-bbbb-cccc-dddd000000c1"})
	if err != nil || len(again) != 0 {
		t.Fatalf("重复追加应为空操作：%v %v", again, err)
	}
	// 无改动就不该落备份（2026-12-12 审查）：以前备份在去重之前，空转调用也会攒出 .bak。
	if baks2, _ := filepath.Glob(path + ".bak-*"); len(baks2) != 1 {
		t.Fatalf("空转调用不得新增备份：%v", baks2)
	}
}

// TestAppendExcludeFileNoTrailingNewline 人工编辑的表末尾没换行时，追加不得粘到最后一行上
// （两条一起失效，而前缀匹配依旧"看着正常"）。
func TestAppendExcludeFileNoTrailingNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "exclude-sessions.txt")
	if err := os.WriteFile(path, []byte("01a00005  # 老条目无结尾换行"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := appendExcludeFile(path, []string{"01a000c1-aaaa-bbbb-cccc-dddd000000c1"}); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimRight(string(body), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("应变成两行（少了换行就粘成一行）：\n%q", body)
	}
	if !strings.HasPrefix(lines[0], "01a00005") || !strings.HasPrefix(lines[1], "01a000c1") {
		t.Fatalf("原条目与新条目都要各自成行：\n%q", body)
	}
}

// TestArchiveExcludes a7：归档的三道闸（.gitignore 未覆盖就拒绝 / dry-run 不落盘 / --apply 才搬）。
//
// 表不入库，搬错一次就只剩 .bak 能救，所以三件事都必须有用例盯着。
func TestArchiveExcludes(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "exclude-sessions.txt")
	body := "# --- 2026 ---\n01cli000  # 活会话\n01de0000  # 早就 forget 掉的\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1) 不在 git 仓库里（等价于 .gitignore 没覆盖）→ 直接拒绝，且不写任何文件
	var buf bytes.Buffer
	if err := archiveExcludes(&buf, db, path, true, false); err == nil || !strings.Contains(err.Error(), ".gitignore") {
		t.Fatalf("未覆盖时应拒绝：%v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != body {
		t.Fatalf("拒绝时不得改表：\n%s", got)
	}
	if _, err := os.Stat(excludeArchivePath(path)); !os.IsNotExist(err) {
		t.Fatal("拒绝时不得创建归档文件")
	}

	// 2) 造一个覆盖了归档名的 git 仓库
	git := func(args ...string) {
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("exclude-sessions*.txt*\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3) dry-run：只报不写
	buf.Reset()
	if err := archiveExcludes(&buf, db, path, false, false); err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if !strings.Contains(buf.String(), "01de0000") || !strings.Contains(buf.String(), "--apply") {
		t.Fatalf("dry-run 应列出将搬的条目并提示 --apply：\n%s", buf.String())
	}
	if got, _ := os.ReadFile(path); string(got) != body {
		t.Fatalf("dry-run 不得改表：\n%s", got)
	}
	if _, err := os.Stat(excludeArchivePath(path)); !os.IsNotExist(err) {
		t.Fatal("dry-run 不得创建归档文件")
	}

	// 4) --apply：搬走僵尸、留下活条目，归档行自带上下文
	//    先预置一行「分节头之前的手写行」：重建归档时不得搞丢（审查 low）。
	if err := os.WriteFile(excludeArchivePath(path), []byte("# 手写：旧机器上的僵尸见备份\n01old000  # 老条目\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := archiveExcludes(&buf, db, path, true, false); err != nil {
		t.Fatalf("apply: %v", err)
	}
	got, _ := os.ReadFile(path)
	if strings.Contains(string(got), "01de0000") || !strings.Contains(string(got), "01cli000") {
		t.Fatalf("搬走后应只剩活条目：\n%s", got)
	}
	if n := len(evalExcludes(path)); n != 1 {
		t.Fatalf("现役条目应剩 1 条，实际 %d", n)
	}
	arch, err := os.ReadFile(excludeArchivePath(path))
	if err != nil {
		t.Fatalf("归档文件没写出来：%v", err)
	}
	if !strings.Contains(string(arch), "01de0000") || !strings.Contains(string(arch), "原注=早就 forget 掉的") {
		t.Fatalf("归档行必须自带上下文：\n%s", arch)
	}
	// 打印的备份名必须是 writeBackup 实际写的那个（重名时它会加 -2/-3）。
	baks, _ := filepath.Glob(path + ".bak-*")
	if len(baks) != 1 || !strings.Contains(buf.String(), filepath.Base(baks[0])) {
		t.Fatalf("输出里的备份名应与实际文件一致（实际 %v）：\n%s", baks, buf.String())
	}
	// 归档去重：同一批 id 再归档一次不得重复写行（重试/重跑是常态），
	// 且必须报告「实际写入 0 条」—— 调用方靠它决定从现役表裁哪些（2026-12-13 审查）。
	done, err := appendArchive(excludeArchivePath(path), nil, []string{"01de0000-aaaa-bbbb-cccc-dddd00000000"}, 1)
	if err != nil {
		t.Fatalf("appendArchive 重复归档: %v", err)
	}
	if len(done) != 0 {
		t.Fatalf("已归档的 id 不该再算写入：%v", done)
	}
	if arch2, _ := os.ReadFile(excludeArchivePath(path)); strings.Count(string(arch2), "01de0000") != 1 {
		t.Fatalf("归档重复写入了同一批 id：\n%s", arch2)
	}
	// 分节里的手写说明行（行首不是 id 形状）不得把同前缀的真条目误判成「已归档」。
	if err := os.WriteFile(excludeArchivePath(path), []byte("# --- 2025 ---\n2026-11 批次：手动补的\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	done, err = appendArchive(excludeArchivePath(path), nil, []string{"2026-11-aaaa-bbbb-cccc-dddd00000000"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 1 {
		t.Fatalf("说明行不是 id，不该阻止归档：写入 %v", done)
	}
	if !strings.Contains(string(arch), "# --- "+strconv.Itoa(time.Now().Year())+" ---") {
		t.Fatalf("归档应按年份分节：\n%s", arch)
	}
	if !strings.Contains(string(arch), "01old000") || !strings.Contains(string(arch), "# 手写：") {
		t.Fatalf("分节头之前的手写行不得被重建吞掉：\n%s", arch)
	}

	// 5) 幂等：再跑一次没有僵尸可搬，表与归档都不再变
	archBefore, _ := os.ReadFile(excludeArchivePath(path))
	buf.Reset()
	if err := archiveExcludes(&buf, db, path, true, false); err != nil {
		t.Fatal(err)
	}
	if archAfter, _ := os.ReadFile(excludeArchivePath(path)); string(archAfter) != string(archBefore) {
		t.Fatal("没有僵尸时归档文件不该变")
	}

	// 6) 「表与本库无关」护栏：一条活/软删都匹配不到 → 拒绝（--force 才放行），
	//    以前对着空库 --apply 会把整张现役表搬空（只剩分节头）。
	path2 := filepath.Join(dir, "exclude-sessions-2.txt")
	if err := os.WriteFile(path2, []byte("01de0000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := archiveExcludes(&buf, db, path2, true, false); err == nil || !strings.Contains(err.Error(), "一条都匹配不到") {
		t.Fatalf("全不匹配时应拒绝：%v", err)
	}
	if got, _ := os.ReadFile(path2); string(got) != "01de0000\n" {
		t.Fatalf("拒绝时不得改表：%s", got)
	}
	if !strings.Contains(buf.String(), "库：") {
		t.Fatalf("输出里要打实际使用的库路径：\n%s", buf.String())
	}
	if err := archiveExcludes(&buf, db, path2, true, true); err != nil {
		t.Fatalf("--force 应放行：%v", err)
	}
}

// TestGoldenFilesGitignored 新建归档文件后 git 不得看见它（.gitignore 通配规则的回归闸）。
//
// 必须用**唯一探针名**：以前这里直接写真的 exclude-sessions.archive.txt 再删掉，
// 而那是唯一的历史口径记录（gitignore'd、不入库、没有别的备份）—— 跑一次 go test
// 就先覆盖再删除，删了找不回来（2026-12-12 审查）。
func TestGoldenFilesGitignored(t *testing.T) {
	root := repoRoot(t)
	probe := "exclude-sessions.probe-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10) + ".txt"
	dir := filepath.Join(root, "bench", "golden")
	path := filepath.Join(dir, probe)
	if err := os.WriteFile(path, []byte("01zzz000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	out, err := exec.Command("git", "-C", root, "status", "--porcelain", "--", "bench/golden/").Output()
	if err != nil {
		t.Skipf("不是 git 仓库或 git 不可用：%v", err)
	}
	if strings.Contains(string(out), probe) {
		t.Fatalf("探针 %s 被 git 看见了（.gitignore 规则没覆盖）：\n%s", probe, out)
	}
	// 通配规则必须同时覆盖真实归档名：只忽略探针不算过
	if err := exec.Command("git", "-C", root, "check-ignore", "-q", filepath.Join(dir, "exclude-sessions.archive.txt")).Run(); err != nil {
		t.Fatalf("真归档名 exclude-sessions.archive.txt 未被忽略：%v", err)
	}
}

// TestWriteBackupNoOverwrite 同一分钟内两次备份不得互相覆盖（表不入库，备份就是唯一证据）。
func TestWriteBackupNoOverwrite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "exclude-sessions.txt")
	a, err := writeBackup(p, []byte("first\n"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := writeBackup(p, []byte("second\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatalf("两次备份写了同一个名字（%s）：后一份会履掉前一份", a)
	}
	if got, _ := os.ReadFile(a); string(got) != "first\n" {
		t.Fatalf("第一份备份被覆掉了：%q", got)
	}
	if got, _ := os.ReadFile(b); string(got) != "second\n" {
		t.Fatalf("第二份备份内容不对：%q", got)
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Skip("找不到仓库根")
		}
		dir = parent
	}
}

// TestAppendArchiveLegacyShortIDDedup 历史归档行是旧 shortSession 口径（先截 8 字节再剔控制符）：
// 新口径 ShortID 先净化再截，同一 id 算出不同短形态；去重必须认旧行，不能重复追加。
func TestAppendArchiveLegacyShortIDDedup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "exclude-sessions.txt")
	arch := excludeArchivePath(path)
	if err := os.WriteFile(arch, []byte("# --- 2026 ---\n01cli00  # 旧口径归档行\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 旧口径：截前 8 字节 "01cli\n00" 再剔换行 → "01cli00"；新口径：先剔换行 → "01cli000"
	done, err := appendArchive(arch, nil, []string{"01cli\n000abc"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 0 {
		t.Fatalf("旧口径归档行应命中去重，不该重复追加：%v", done)
	}
	// 净化后为空的 id 不该写出空行
	done, err = appendArchive(arch, nil, []string{" \n\t"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 0 {
		t.Fatalf("净化后为空的 id 应跳过：%v", done)
	}
}
