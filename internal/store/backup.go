package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 迁移前快照保留份数。为什么是 2 而不是 1：升级踩坑时人往往先跑一次旧二进制确认，
// 再跑一次新版 —— 只留 1 份会把"出问题之前那一刻"覆盖掉。
const preMigrationKeep = 2

// preMigrationBackupPrefix 自己生成的目录/文件名前缀，清理时只碰这一族（别的文件一概不动）。
const preMigrationBackupPrefix = "mnemo-pre-v"

// IsPreMigrationBackup 判断 .backups 里的一个文件名是否本包生成的“迁移前快照”。
//
// 给 `mnemo db backup --keep N` 用：它的保留策略扫的是整个 `mnemo-*.db`，
// 不排除这一族的话，用户跑一次手动备份就会把回滚点删掉（快照只在升级那一刻生成，
// 没了就再也拿不到）。
func IsPreMigrationBackup(name string) bool {
	return strings.HasPrefix(name, preMigrationBackupPrefix) && strings.HasSuffix(name, ".db")
}

// PreMigrationBackupName 快照文件名（导出：测试与“找最新回滚点”的地方要用）。
func PreMigrationBackupName(from int, at time.Time) string {
	return fmt.Sprintf("%s%d-%s.db", preMigrationBackupPrefix, from, at.UTC().Format("20060102-150405"))
}

// preMigrationBackup 在跑迁移前把库快照到 `<库目录>/.backups/`。
//
// 为什么需要（2026-11-28 补）：迁移链此前**没有任何保险**——升级是在真库上原地跑 SQL，
// 一旦某个脚本中途失败或写错，用户唯一的退路是"上游发布补丁"。而快照的成本是
// 一次 VACUUM INTO（828 MB 实测 1.3 s），只在**版本号确实要变**时发生，一次升级一辈子跑一次。
//
// 三条约定：
//  1. 快照失败就**不迁移**（返回错误）。没有备份的自动迁移比不迁移危险得多；
//     `MNEMO_NO_PREBACKUP=1` 是显式逃生口（例如只读挂载的备份盘上做检查）。
//  2. 只删自己生成的 `mnemo-pre-v*.db`（含同名 -wal/-shm），保留最近 preMigrationKeep 份。
//  3. 文件名里的版本号是**迁移起点**（`mnemo-pre-v8-…` = v8 → 最新的那次）。
func preMigrationBackup(db *sql.DB, dbPath string, from int) (string, error) {
	if os.Getenv("MNEMO_NO_PREBACKUP") == "1" {
		return "", nil
	}
	dir := filepath.Join(filepath.Dir(dbPath), ".backups")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("建备份目录 %s: %w", dir, err)
	}
	base := strings.TrimSuffix(PreMigrationBackupName(from, time.Now()), ".db")
	dst := filepath.Join(dir, base+".db")
	for i := 2; exists(dst) && i < 100; i++ { // 同一秒内连开两个进程也不会互相覆盖
		dst = filepath.Join(dir, fmt.Sprintf("%s-%d.db", base, i))
	}
	// VACUUM INTO 给的是一致快照（不受 WAL 里未 checkpoint 的页影响），且不需要额外磁盘校验。
	if _, err := db.Exec("VACUUM INTO '" + strings.ReplaceAll(dst, "'", "''") + "'"); err != nil {
		return "", fmt.Errorf("迁移前快照 %s: %w", dst, err)
	}
	prunePreMigrationBackups(dir)
	return dst, nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// prunePreMigrationBackups 只清理 preMigrationBackup 自己生成的文件。
//
// 排序用文件名（时间戳是定长且按字典序 == 时间序），不依赖 mtime ——
// 跨机器拷贝过来的文件 mtime 常常一样。
func prunePreMigrationBackups(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range ents {
		if e.IsDir() || !IsPreMigrationBackup(e.Name()) {
			continue
		}
		names = append(names, e.Name())
	}
	if len(names) <= preMigrationKeep {
		return
	}
	sort.Strings(names)
	for _, n := range names[:len(names)-preMigrationKeep] {
		p := filepath.Join(dir, n)
		os.Remove(p)
		os.Remove(p + "-wal")
		os.Remove(p + "-shm")
	}
}
