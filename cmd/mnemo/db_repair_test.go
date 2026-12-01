package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestDBRepairAndDoctorDrift 缺对象时 doctor 要报、db repair 要能补、补完 doctor 不再报。
//
// 守的是 2026-11-26 的事故：`session_vectors` 在真库里不见了，pro 向量层静默失效，
// en-80 从 43/51/54 掉到 7/14/20（比 base 还差），而 doctor 报"0 问题"——
// 因为它把 VectorCoverage 的 err 吞了，且没有任何 schema 漂移检查。
func TestDBRepairAndDoctorDrift(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`DROP TABLE session_vectors`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// ① doctor 必须报出来（且要指明命令）
	// doctor 有问题时退出码非 0，这是预期行为（有漂移=有问题），只看输出
	out, _ := runCLI(t, "doctor", "--db", dbPath)
	if !strings.Contains(out, "session_vectors") || !strings.Contains(out, "mnemo db repair") {
		t.Fatalf("doctor 应报缺对象并给出修复命令：\n%s", out)
	}

	// ② --dry 只看不改
	out, err = runCLI(t, "db", "repair", "--db", dbPath, "--dry")
	if err != nil {
		t.Fatalf("db repair --dry: %v\n%s", err, out)
	}
	if !strings.Contains(out, "session_vectors") || !strings.Contains(out, "--dry") {
		t.Fatalf("--dry 应列出缺的对象：\n%s", out)
	}
	db2, _ := store.Open(dbPath)
	var n int
	_ = db2.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name='session_vectors'`).Scan(&n)
	db2.Close()
	if n != 0 {
		t.Fatal("--dry 不该真建表")
	}

	// ③ 真补 → 表回来、doctor 不再报
	if out, err = runCLI(t, "db", "repair", "--db", dbPath); err != nil {
		t.Fatalf("db repair: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已补建") {
		t.Fatalf("应报告补建结果：\n%s", out)
	}
	out, _ = runCLI(t, "doctor", "--db", dbPath)
	if strings.Contains(out, "库缺 schema.sql 声明") {
		t.Fatalf("补完不该再报漂移：\n%s", out)
	}
}

// TestDBBackupConsistentAndPrunes 备份必须是**一致快照**且按保留数清理自己的旧文件。
//
// 为什么不能用 cp（本会话实测）：库在 WAL 下可能正被维护写入，cp 出来的副本直接
// "database disk image is malformed"。VACUUM INTO 在读事务里生成一致副本。
func TestDBBackupConsistentAndPrunes(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var want int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&want); err != nil {
		t.Fatal(err)
	}
	db.Close()

	dir := filepath.Join(t.TempDir(), "bk")
	out, err := runCLI(t, "db", "backup", "--db", dbPath, "--dir", dir)
	if err != nil {
		t.Fatalf("db backup: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已备份") {
		t.Fatalf("应报告备份路径：\n%s", out)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读备份目录: %v", err)
	}
	// `.snapshot` 是快照的"冻结名片"（守卫靠它认身份），不算备份份数。
	var dbs []os.DirEntry
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".db") {
			dbs = append(dbs, e)
		}
	}
	if len(dbs) != 1 {
		t.Fatalf("应生成 1 份备份，实际 %d err=%v", len(dbs), err)
	}
	ents = dbs
	if !strings.HasPrefix(ents[0].Name(), "mnemo-v") || !strings.HasSuffix(ents[0].Name(), ".db") {
		t.Fatalf("备份文件名不符合约定：%s", ents[0].Name())
	}

	// 备份能当库打开，且内容一致（一致性快照）
	bdb, err := store.OpenRead(filepath.Join(dir, ents[0].Name()))
	if err != nil {
		t.Fatalf("备份打不开（快照不一致？）：%v", err)
	}
	var got int
	if err := bdb.R().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	bdb.Close()
	if got != want {
		t.Fatalf("备份里事件数 %d ≠ 原库 %d", got, want)
	}

	// 保留策略：再备两次 → 只剩 keep 份（默认 2）；别的文件一概不动
	keepMe := filepath.Join(dir, "别删我.txt")
	if err := os.WriteFile(keepMe, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 升级前的回滚点也不能被它清掉（名字长得像备份，但它不是“我的备份”。）
	rollback := filepath.Join(dir, store.PreMigrationBackupName(8, time.Now().Add(-24*time.Hour)))
	if err := os.WriteFile(rollback, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := runCLI(t, "db", "backup", "--db", dbPath, "--dir", dir); err != nil {
			t.Fatalf("第 %d 次备份失败：%v", i+2, err)
		}
	}
	ents, _ = os.ReadDir(dir)
	var backs int
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "mnemo-v") && strings.HasSuffix(e.Name(), ".db") {
			backs++
		}
	}
	if backs != 2 {
		t.Fatalf("保留策略应留 2 份，实际 %d", backs)
	}
	if _, err := os.Stat(keepMe); err != nil {
		t.Fatal("保留策略只该清理 mnemo-*.db，别的文件被删了")
	}
	if _, err := os.Stat(rollback); err != nil {
		t.Fatal("迁移前快照（回滚点）被 db backup 的保留策略删了")
	}
}
