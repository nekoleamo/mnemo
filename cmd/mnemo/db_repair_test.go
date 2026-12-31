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
	// doctor 有问题时退出码非 0，这是预期行为（有漂移=有问题）：err 必须非 nil，
	// 否则「doctor 崩了但输出为空」也会让下面的反向文案断言假通过
	// （2026-12-31 审查 · class=test-assertion-weak）。
	out, derr := runCLI(t, "doctor", "--db", dbPath)
	if derr == nil {
		t.Fatalf("有 schema 漂移时 doctor 应非零退出（err=nil）：\n%s", out)
	}
	if !strings.Contains(out, "session_vectors") || !strings.Contains(out, "mnemo db repair") {
		t.Fatalf("doctor 应报缺对象并给出修复命令（err=%v）：\n%s", derr, out)
	}

	// ② --dry 只看不改
	out, err = runCLI(t, "db", "repair", "--db", dbPath, "--dry")
	if err != nil {
		t.Fatalf("db repair --dry: %v\n%s", err, out)
	}
	if !strings.Contains(out, "session_vectors") || !strings.Contains(out, "--dry") {
		t.Fatalf("--dry 应列出缺的对象：\n%s", out)
	}
	db2 := openTestDB(t, dbPath)
	if n := queryInt(t, db2, `SELECT COUNT(*) FROM sqlite_master WHERE name='session_vectors'`); n != 0 {
		db2.Close()
		t.Fatal("--dry 不该真建表")
	}
	db2.Close()

	// ③ 真补 → 表回来、doctor 不再报
	if out, err = runCLI(t, "db", "repair", "--db", dbPath); err != nil {
		t.Fatalf("db repair: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已补建") {
		t.Fatalf("应报告补建结果：\n%s", out)
	}
	// 正面断言 exit 0：只做反向文案检查的话，doctor 崩掉/输出为空也照样通过。
	out, derr = runCLI(t, "doctor", "--db", dbPath)
	if derr != nil {
		t.Fatalf("补完后 doctor 应 exit 0（err=%v）：\n%s", derr, out)
	}
	if strings.Contains(out, "库缺 schema.sql 声明") {
		t.Fatalf("补完不该再报漂移（err=%v）：\n%s", derr, out)
	}
	// 表真回来了才算补上（不能只看文案）。
	db3 := openTestDB(t, dbPath)
	if n := queryInt(t, db3, `SELECT COUNT(*) FROM sqlite_master WHERE name='session_vectors'`); n != 1 {
		db3.Close()
		t.Fatal("repair 后 session_vectors 应存在")
	}
	db3.Close()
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
	ents, err = os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读备份目录失败（不能吞 err）：%v", err)
	}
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

// TestDoctorEmptyDBReportsSchemaDrift 空库（0 会话）也必须报 schema 漂移与库级体检。
//
// 为什么单独钉（2026-12-30 审查 · class=kill-warn-dropped 同根因）：dbLayerCheck 里的
// checkSchemaDrift / checkNotesHealth / checkDocLayer 等只读 schema 与元数据，不依赖会话数；
// 以前它们被 derivedGapCheck 的 `counts.Sessions > 0` 门住，实测空库 DROP TABLE
// session_vectors 后 doctor 一声不吭，只能等召回悄悄变差。
func TestDoctorEmptyDBReportsSchemaDrift(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// dataRoot() 优先读 MNEMO_HOME、domain.Resolve 优先读 MNEMO_DOMAIN（都排在 HOME/meta 之前）：
	// 不隔离这两条，断言会依赖开发机环境（2026-12-31 审查 low）。
	t.Setenv("MNEMO_HOME", t.TempDir())
	t.Setenv("MNEMO_DOMAIN", "")
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	t.Setenv("MNEMO_RERANK_URL", "")
	dbPath := filepath.Join(t.TempDir(), "empty.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", "", "--tier", "base"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db := openTestDB(t, dbPath)
	if _, err := db.W().Exec(`DROP TABLE session_vectors`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	problems, rows := runDoctorRows(t, dbPath)
	if n := len(rowsWith(rows, "warn", "库缺 schema.sql 声明的")); n != 1 {
		t.Fatalf("空库上 schema 漂移必须恰好报一条 ⚠（不能被 counts.Sessions > 0 门住），实际 %d 条：%+v", n, rows)
	}
	if n := len(rowsWith(rows, "info", "笔记 0 条")); n != 1 {
		t.Fatalf("空库上库级体检（笔记/页/文档层）也要跑，应有「笔记 0 条」中性行一条，实际 %d 条：%+v", n, rows)
	}
	if problems == 0 {
		t.Fatal("空库 + schema 漂移时 doctor problems 不该为 0")
	}
	// 周回归留痕 / 域包↔评测集 这两项也不读会话表：0 会话时照样必须出现
	// （2026-12-30 审查 · 同 kill-warn-dropped 根因：它们以前被 counts.Sessions > 0 门住）。
	// 评测快照（checkEvalSnapshots）只在 /tmp 有评测快照时才出行，这里不造夹具、不断言它。
	if n := len(rowsWith(rows, "info", "周任务：")); n != 1 {
		t.Fatalf("空库上「周任务」体检行也要出现（不依赖会话数），实际 %d 条：%+v", n, rows)
	}
	if n := len(rowsWith(rows, "ok", "域包 ")); n != 1 {
		t.Fatalf("空库上「域包」体检行也要出现（不依赖会话数），实际 %d 条：%+v", n, rows)
	}
}
