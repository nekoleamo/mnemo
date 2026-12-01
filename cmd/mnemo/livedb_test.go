package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// 活库守卫的判据（2026-12-01：本轮两次把环境噪声当成代码回归，各查半小时）。
//
// 守四件事：
//  1. 有后台维护锁 / 有未 checkpoint 的 WAL / 就是默认库 ⇒ 拦，除非 --allow-live；
//  2. 干净的快照（VACUUM INTO 出来、没人写）⇒ 放行，一句废话都不打；
//  3. 临时目录里的库 ⇒ 放行（文档的量数配方就是 MNEMO_DB=/tmp/snap.db，测试库也在那儿）；
//  4. --allow-live 后要提示"这些数只当参考"，不是静默放行。
func TestGuardLiveDB(t *testing.T) {
	// 临时目录里造库：先关掉"临时目录豁免"，否则全都会被放过
	old := liveGuardTempRoot
	liveGuardTempRoot = filepath.Join(t.TempDir(), "不是临时目录")
	defer func() { liveGuardTempRoot = old }()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	if err := os.WriteFile(dbPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_DB", filepath.Join(dir, "别的库.db")) // 默认库指到别处，先隔离掉"默认库"那条
	run := func(allow bool) (string, error) {
		var buf bytes.Buffer
		c := &cobra.Command{}
		c.SetErr(&buf)
		c.SetOut(&buf)
		err := guardLiveDB(c, dbPath, allow)
		return buf.String(), err
	}

	// 干净的快照：不拦、不打字
	if msg, err := run(false); err != nil || msg != "" {
		t.Fatalf("干净快照不该拦：err=%v msg=%q", err, msg)
	}

	// 维护锁 = 活库
	if err := os.WriteFile(dbPath+".maint.lock", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	msg, err := run(false)
	if err == nil {
		t.Fatalf("有 maint.lock 必须拦，实际放行：%s", msg)
	}
	if !strings.Contains(err.Error(), "--allow-live") || !strings.Contains(err.Error(), "maint.lock") {
		t.Fatalf("报错要说清原因和出路：%v", err)
	}
	if msg, err = run(true); err != nil {
		t.Fatalf("--allow-live 后应放行：%v %s", err, msg)
	}
	if !strings.Contains(msg, "只当参考") {
		t.Fatalf("--allow-live 后应提示数字只当参考：%q", msg)
	}
	os.Remove(dbPath + ".maint.lock")

	// 未 checkpoint 的 WAL = 有人在写（活库，或 cp 出来的脏副本）
	if err := os.WriteFile(dbPath+"-wal", []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := run(false); err == nil || !strings.Contains(err.Error(), "WAL") {
		t.Fatalf("非空 WAL 必须拦：%v", err)
	}
	// 空的 -wal（SQLite 关连接后留下的 0 B 文件）不算：重复量同一份快照是正常操作
	if err := os.WriteFile(dbPath+"-wal", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if msg, err := run(false); err != nil || msg != "" {
		t.Fatalf("0 B 的 -wal 不该拦：err=%v msg=%q", err, msg)
	}

	// 默认库（同路径或软链）也拦：不带 --db 的命令写的就是它
	t.Setenv("MNEMO_DB", dbPath)
	if _, err := run(false); err == nil || !strings.Contains(err.Error(), "默认库") {
		t.Fatalf("默认库必须拦：%v", err)
	}

	// 临时目录豁免：同一份"脏"库放进临时目录就不拦（否则会把人逼成无脑 --allow-live）
	liveGuardTempRoot = dir
	if msg, err := run(false); err != nil {
		t.Fatalf("临时目录里的库应放行：%v %s", err, msg)
	}
}

// TestSnapshotMarkerBeatsEvidence 快照名片优先于"活库证据"。
//
// 依据：留存的快照（~/.mnemo/weekly-snap/）不是临时目录，而它的 -wal 可能非空、
// 甚至同目录就有维护锁的残留。没有名片的话，"复现上周的数"这一步会被拦下来 ——
// 而那正是趋势曲线唯一的价值。所以 `db backup` 必须写名片，守卫必须先读它。
func TestSnapshotMarkerBeatsEvidence(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "snap.db")
	if err := os.WriteFile(dbPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 两个"活库"证据都造上
	if err := os.WriteFile(dbPath+".maint.lock", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath+"-wal", []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := liveGuardTempRoot
	liveGuardTempRoot = filepath.Join(dir, "不是临时目录")
	defer func() { liveGuardTempRoot = old }()
	t.Setenv("MNEMO_DB", filepath.Join(dir, "别的库.db"))

	var buf bytes.Buffer
	c := &cobra.Command{}
	c.SetErr(&buf)
	c.SetOut(&buf)
	if err := guardLiveDB(c, dbPath, false); err == nil {
		t.Fatalf("没有名片时应拦：%s", buf.String())
	}
	if err := writeSnapshotMarker(dbPath, "/源/库.db", 17); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := guardLiveDB(c, dbPath, false); err != nil {
		t.Fatalf("有快照名片应放行：%v", err)
	}
	if !strings.Contains(buf.String(), "快照") {
		t.Fatalf("应提示这是快照与冻结时间：%q", buf.String())
	}
}

// TestDBBackupWritesMarker `mnemo db backup --out` 必须给快照留名片（守卫靠它认身份）。
func TestDBBackupWritesMarker(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out := filepath.Join(t.TempDir(), "snap.db")
	if o, err := runCLI(t, "db", "backup", "--db", dbPath, "--out", out); err != nil {
		t.Fatalf("db backup: %v\n%s", err, o)
	}
	m, ok := readSnapshotMarker(out)
	if !ok {
		t.Fatalf("没写快照名片：%s", out+".snapshot")
	}
	if m.From != dbPath || m.Schema == 0 || m.At == 0 {
		t.Fatalf("名片内容不对：%+v", m)
	}
}
