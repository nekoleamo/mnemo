package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// deadTables 历史上建过、但从没有任何代码读写的表（2026-11-25 从 schema.sql 删除）。
//
// 为什么留这个清单在代码里：老库（squash 之前建的）里它们还在。删表是破坏性动作，
// 不能自动做（用户可能自己拿 sqlite3 写过东西），但**必须能一条命令清掉**，
// 否则"库比 schema 胖 300 MB"这件事永远不会有人处理。
var deadTables = []string{
	"event_symbols", "repo_notes", "handoffs", "tombstones", "jobs", "llm_calls",
	// facts 在 2026-11-28 被**启用**了（schema v11 事实层，B1），不再是死表 ——
	// 它的兄弟 facts_fts 仍是死的（事实层不建 FTS：只有几百条，reflect 里按重合度排）。
	// `entities` 2026-11-29 同理移出（v14 的实体层启用）；留着会让 `db prune` 删掉刚建的表，
	// `doctor` 也会把它报成“库里多出来的表”。
	"facts_fts", "edges", "observations", "observation_evidence",
	// LSA（截断 SVD）随页聚类改规则一起删（2026-11-25）：8 s 重建 / 42 MB，
	// 换来的聚类质量提升从未被量到，而聚类不参与召回。
	// lsa_terms 是同一批的漏网之鱼（2026-11-26 发现：库里 0 行、schema 已无、清单里没有
	// → doctor 与 compact 都看不见它）。
	"lsa_docs", "lsa_meta", "lsa_terms",
	// 会话级伪文档（2026-11-27 发现）：schema.sql 里写着"v11 已整段删除、连同表一起"，
	// 但那是**新库**的形状；老库里这三张表还在（本机 0 行）。标题伪文档（v9 的
	// session_titles）是**另一条**通道，与它们无关 —— 别一起删。
	"session_docs", "session_docs_fts", "session_docs_cjk",
}

func dbCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "db",
		Short: "库维护：备份 / 补缺对象 / 清死表 / 压缩 / 回填 project",
	}
	c.AddCommand(dbBackupCmd(), dbRepairCmd(), dbPruneCmd(), dbCompactCmd(), dbNormalizeProjectsCmd(), dbRefillCmd())
	return c
}

// dbRepairCmd 把 schema.sql 声明、但库里缺失的对象（表/视图/索引/触发器）补建出来。
//
// 为什么需要（2026-11-26 的事故）：`session_vectors` 在真库里**不存在**，而 tier=pro 的
// 英文召回完全依赖它 —— en-80 从 43/51/54 掉到 7/14/20（比 base 还差），doctor 却报 0 问题。
// 根因是迁移链只升级**已有**对象，从不补 `schema.sql` 后来新增的对象。
// 补缺不改已有对象（列级漂移要重建表，风险不同量级），先 --dry 看一眼再决定。
func dbRepairCmd() *cobra.Command {
	var dbPath string
	var dry bool
	c := &cobra.Command{
		Use:   "repair",
		Short: "补建 schema.sql 声明但库里缺失的对象（表/视图/索引/触发器）",
		Long: `只做“补缺”：创建缺失的对象，不改已有对象，不动数据。

典型场景：老库建于某张表加入 schema.sql 之前 —— 那段功能会**静默失效**
（例：缺 session_vectors → pro 向量路整条被闸撑，英文召回比 base 还差）。

  mnemo db repair --dry   # 只看缺什么
  mnemo db repair         # 补建`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			miss, err := db.MissingObjects()
			if err != nil {
				return err
			}
			if len(miss) == 0 {
				fmt.Fprintln(out, "没有缺失对象（库与 schema.sql 一致）")
				return nil
			}
			for _, o := range miss {
				fmt.Fprintf(out, "  %-8s %s\n", o.Type, o.Name)
			}
			fmt.Fprintf(out, "合计 %d 个对象缺失\n", len(miss))
			if dry {
				fmt.Fprintln(out, "（--dry：未改动库）")
				return nil
			}
			done, err := db.RepairSchema()
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "已补建 %d 个对象（数据未动；若缺的是派生层表，接着跑一次 mnemo maintain）\n", len(done))
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.BoolVar(&dry, "dry", false, "只看缺什么，不改库")
	return c
}

// dbBackupCmd 用 VACUUM INTO 做一致快照，并按文件名保留最近 N 份。
//
// 为什么不能用 cp（本会话实测）：库在 WAL 下可能正被维护/索引写入，`cp` 出来的副本
// 直接 `database disk image is malformed`。VACUUM INTO 会在读事务里生成一致副本。
// schemaVersion 读库的 schema 版本（不开写连接，不触发迁移）。
func schemaVersion(dbPath string) (int, error) {
	db, err := store.OpenRead(dbPath)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var v int
	if err := db.R().QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return 0, fmt.Errorf("读 user_version: %w", err)
	}
	return v, nil
}

// backupSnapshot 把 dbPath 冻结成 dst（VACUUM INTO + 写冻结名片），不参与保留策略。
//
// 抽出来是因为有两个调用方：`db backup` 与 `bench auto`（后台自动评测先冻结再量）。
// 只读打开 —— 备份命令绝不该顺手迁移用户的库。返回源库的 schema 版本。
func backupSnapshot(dbPath, dst string) (int, error) {
	db, err := store.OpenRead(dbPath)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var dbVer int
	if err := db.R().QueryRow(`PRAGMA user_version`).Scan(&dbVer); err != nil {
		return 0, fmt.Errorf("读 user_version: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	// 路径要当字面量传给 SQL（VACUUM INTO 不支持参数绑定）；只读连接也能跑（读事务内取一致快照）
	if _, err := db.R().Exec(`VACUUM INTO '` + strings.ReplaceAll(dst, "'", "''") + `'`); err != nil {
		return 0, fmt.Errorf("VACUUM INTO %s: %w", dst, err)
	}
	// 留一张"冻结名片"：`bench eval/inject` 的活库守卫读它，于是留存下来复量时
	// 不会被当成活库拦下（快照自己声明身份，比让守卫猜路径可靠得多）。
	if err := writeSnapshotMarker(dst, dbPath, dbVer); err != nil {
		_ = os.Remove(dst)
		return 0, fmt.Errorf("写快照名片: %w", err)
	}
	return dbVer, nil
}

func dbBackupCmd() *cobra.Command {
	var dbPath, dir, outPath string
	var keep int
	c := &cobra.Command{
		Use:   "backup",
		Short: "做一份一致快照（VACUUM INTO）并按保留数清理旧备份",
		Long: `默认落到库同目录的 .backups/，文件名带 schema 版本与时间戳；--keep 控制保留几份（默认 2）。

  mnemo db backup                    # .backups/mnemo-v5-20261126-0712.db
  mnemo db backup --out /tmp/x.db    # 指定文件（不参与保留策略）`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := os.Stat(dbPath); err != nil {
				return fmt.Errorf("库不存在：%s", dbPath)
			}
			// **只读打开**：备份命令绝不该顺手迁移用户的库（实测踩过：它会把 v5 升成 v6 再备份，
			// 备份文件名还写着新版本 —— 你以为是"备份了现在的样子"，其实库已经被改过了）。
			dst := outPath
			if dst == "" {
				dbVer, err := schemaVersion(dbPath)
				if err != nil {
					return err
				}
				if dir == "" {
					dir = filepath.Join(filepath.Dir(dbPath), ".backups")
				}
				dst = filepath.Join(dir, fmt.Sprintf("mnemo-v%d-%s.db", dbVer,
					time.Now().Format("20060102-150405")))
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			// 同一秒内连备两次会撞名（测试与脚本都会）：加序号而不是报错
			if outPath == "" {
				for i := 2; ; i++ {
					if _, err := os.Stat(dst); err != nil {
						break
					}
					dst = filepath.Join(filepath.Dir(dst),
						strings.TrimSuffix(filepath.Base(dst), ".db")+fmt.Sprintf("-%d.db", i))
				}
			} else if _, err := os.Stat(dst); err == nil {
				return fmt.Errorf("%s 已存在（VACUUM INTO 不会覆盖）", dst)
			}
			// 路径要当字面量传给 SQL（VACUUM INTO 不支持参数绑定）；只读连接也能跑（读事务内取一致快照）
			dbVer, err := backupSnapshot(dbPath, dst)
			if err != nil {
				return err
			}
			fi, err := os.Stat(dst)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "已备份 %s（%.1f MB，schema v%d）\n", dst, float64(fi.Size())/(1<<20), dbVer)
			if _, err := os.Stat(dst + ".snapshot"); err != nil {
				fmt.Fprintf(out, "（快照名片没写上：%v —— 复量时可能被当成活库，需要 --allow-live）\n", err)
			}
			if outPath != "" {
				return nil // 指定文件不参与保留策略
			}
			return pruneBackups(out, filepath.Dir(dst), keep)
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&dir, "dir", "", "备份目录（默认 <库目录>/.backups）")
	f.StringVar(&outPath, "out", "", "指定备份文件（给了就不参与保留策略）")
	f.IntVar(&keep, "keep", 2, "保留最近几份（按文件名时间戳）")
	return c
}

// dbPruneCmd 按龄裁剪外置正文（event_blobs）——本项目唯一"召回不读、只服务一个入口"的大表。
//
// 判据来自实测（2026-11-26）：blobs 81.5 MB / 26.5k 行，压缩等级已无油水
// （default 41% / better 41% / best 39%），而 30 天前的占 75% —— 真正的杠杆是"留不留"。
// 它是**有损**操作，所以只做成显式命令，默认不动。
func dbPruneCmd() *cobra.Command {
	var dbPath string
	var olderDays int
	var dry, yes bool
	c := &cobra.Command{
		Use:   "prune",
		Short: "按龄裁剪外置正文（event_blobs）：只影响 mnemo blob，不动事件与召回",
		Long: "**有损**：删掉的是老事件的完整原文（只有 mnemo blob 会读不到；召回用的是 events.text 的 2 KB 前缀，不受影响）。\n" +
			"压缩率已无油水（实测 default 41% / better 41% / best 39%；去重只省 1%），所以这是省磁盘的唯一杠杆 ——\n" +
			"按质量优先的规矩，它默认不跑，要删必须显式 --yes。\n\n" +
			"event_blobs 存的是超过内联上限的完整原文；召回不读它（用的是 events.text 的 2 KB 前缀），" +
			"只有 mnemo blob <event-id> 会读，所以老事件的外置正文是纯磁盘成本。\n\n" +
			"  mnemo db prune --blobs-older 30 --dry    # 先看能省多少（不删）\n" +
			"  mnemo db prune --blobs-older 30 --yes    # 真删（之后跑 db compact --vacuum 才真回收磁盘）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if olderDays <= 0 && !dry {
				return fmt.Errorf("要么给 --blobs-older <天>，要么用 --dry 看现状")
			}
			if !dry && !yes {
				return fmt.Errorf("这是**有损**操作（删掉老事件的完整原文，只有 `mnemo blob` 会读不到）：先 --dry 看多大、再 --yes 确认")
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			cut := int64(0)
			if olderDays > 0 {
				cut = time.Now().AddDate(0, 0, -olderDays).UnixMilli()
			}
			st, err := db.BlobStatsOf(cut)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "外置正文：%d 行 / %.1f MB（压缩后）\n", st.Rows, float64(st.Bytes)/(1<<20))
			if olderDays <= 0 {
				return nil
			}
			fmt.Fprintf(out, "其中早于 %d 天：%d 行 / %.1f MB（占全部 %.0f%%）\n",
				olderDays, st.OldRows, float64(st.OldBytes)/(1<<20), pctOf(st.OldBytes, st.Bytes))
			if st.OldRows == 0 {
				return nil
			}
			if dry {
				fmt.Fprintln(out, "（--dry：未删除）")
				return nil
			}
			rows, bytes, err := db.PruneBlobs(cut)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "已删 %d 行 / %.1f MB；接着跑 mnemo db compact --vacuum 才能把磁盘收回来\n",
				rows, float64(bytes)/(1<<20))
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.IntVar(&olderDays, "blobs-older", 0, "删掉早于 N 天的外置正文（0 = 不动）")
	f.BoolVar(&dry, "dry", false, "只看能省多少，不删")
	f.BoolVar(&yes, "yes", false, "确认执行有损删除（不给就只打印预览）")
	return c
}

// pctOf 整数占比（分母 0 时返回 0，避免 NaN 打印）。
func pctOf(part, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(part) / float64(total) * 100
}

// pruneBackups 只清理**自己生成的** mnemo-*.db（别的文件一概不碰），保留最近 keep 份。
//
// 迁移前快照（`mnemo-pre-vN-*.db`）不算“备份”而算“回滚点”：它只在升级那一刻生成，
// 删了就再也拿不到，所以既不参与保留策略，也不被清理。
func pruneBackups(out io.Writer, dir string, keep int) error {
	if keep < 0 {
		return nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	type bkp struct {
		path string
		ts   int64
	}
	var all []bkp
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if !strings.HasPrefix(n, "mnemo-") || !strings.HasSuffix(n, ".db") {
			continue
		}
		if store.IsPreMigrationBackup(n) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		all = append(all, bkp{filepath.Join(dir, n), info.ModTime().Unix()})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ts > all[j].ts })
	for i, b := range all {
		if i < keep {
			continue
		}
		// 同名的 -wal/-shm/快照名片 一起清（否则 .backups 里会留一堆孤儿文件）
		for _, suf := range []string{"-wal", "-shm", ".snapshot"} {
			_ = os.Remove(b.path + suf)
		}
		if err := os.Remove(b.path); err != nil {
			return err
		}
		fmt.Fprintf(out, "已清理旧备份 %s\n", filepath.Base(b.path))
	}
	return nil
}

// syncMetaVersion 把 meta.schema_version 对齐到二进制期望的版本（与 PRAGMA 同步）。
func syncMetaVersion(out io.Writer, db *store.DB) {
	got, _ := db.MetaGet("schema_version")
	want := fmt.Sprintf("%d", store.SchemaVersion)
	if got == want {
		return
	}
	if err := db.MetaSet("schema_version", want); err == nil {
		fmt.Fprintf(out, "已把 meta.schema_version 从 %q 对齐到 %s\n", got, want)
	}
}

// freelistMB 可回收空间（freelist 页 × 页大小），用于"压掉了多少"的对照。
func freelistMB(db *store.DB) (string, error) {
	var pages, size int64
	if err := db.R().QueryRow(`PRAGMA freelist_count`).Scan(&pages); err != nil {
		return "", err
	}
	if err := db.R().QueryRow(`PRAGMA page_size`).Scan(&size); err != nil {
		return "", err
	}
	return fmt.Sprintf("%.1f MB", float64(pages*size)/(1<<20)), nil
}

func dbCompactCmd() *cobra.Command {
	var dbPath string
	var vacuum, dry bool
	c := &cobra.Command{
		Use:   "compact",
		Short: "删掉 schema 里已经没有的零引用表（--vacuum 再把文件压实）",
		Long: `删掉 2026-11-25 squash 之前的零引用表：` + strings.Join(deadTables, " ") + `

为什么手动而不是自动：删表不可逆。老库里这些表**通常**是空的，但如果你自己拿
sqlite3 往里写过东西，那它就不是"死表"了 —— 所以先 --dry 看一眼行数再决定。

  mnemo db compact --dry       # 只看每张表有多少行
  mnemo db compact             # 删表（不压实文件，秒级）
  mnemo db compact --vacuum    # 删表 + VACUUM（大库要几十秒，能真回收磁盘）`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			type tbl struct {
				name string
				rows int64
				kb   int64
			}
			var found []tbl
			var totalRows, totalKB int64
			for _, name := range deadTables {
				var n int64
				var kb int64
				// 表不存在 → 跳过（新库/squash 之后建的库本来就没有）
				err := db.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = ?1`, name).Scan(&n)
				if err != nil || n == 0 {
					continue
				}
				if err := db.R().QueryRow(`SELECT COUNT(*) FROM "` + name + `"`).Scan(&n); err != nil {
					n = -1 // 虚拟表（fts）用 COUNT(*) 有时会报错，行数不是重点
				}
				_ = db.R().QueryRow(`SELECT COALESCE(SUM(pgsize),0)/1024 FROM dbstat WHERE name LIKE ?1`,
					name+"%").Scan(&kb)
				found = append(found, tbl{name, n, kb})
				totalRows += n
				totalKB += kb
			}
			vacuumNow := func() error {
				if !vacuum {
					fmt.Fprintln(out, "提示：加 --vacuum 才能把磁盘真正收回来（几十秒，库大的话更久）")
					return nil
				}
				// VACUUM 在 WAL 下要求没有其他写连接；这里只有本进程，直接跑。
				before, _ := freelistMB(db)
				if _, err := db.W().Exec(`VACUUM`); err != nil {
					return fmt.Errorf("VACUUM: %w（库被占用时先停掉别在用 mnemo 的进程）", err)
				}
				after, _ := freelistMB(db)
				fmt.Fprintf(out, "已 VACUUM（文件已压实：可回收空洞 %s → %s）\n", before, after)
				return nil
			}
			if len(found) == 0 {
				fmt.Fprintln(out, "没有零引用表（这个库已经是 squash 之后的形状）")
				// 库里已经干净，但 user_version 还停在 squash 之前的号：
				// 对齐一下，免得 doctor 一直报"库比二进制新"。
				var uv int
				if err := db.R().QueryRow(`PRAGMA user_version`).Scan(&uv); err == nil && uv > store.SchemaVersion {
					if _, err := db.W().Exec(fmt.Sprintf("PRAGMA user_version = %d", store.SchemaVersion)); err != nil {
						return err
					}
					fmt.Fprintf(out, "已把 user_version 从 %d 对齐到 %d\n", uv, store.SchemaVersion)
				}
				// meta.schema_version 也要对齐：它和 PRAGMA 是两个数（前者给人看、后者给迁移用），
				// 只改一个就会出现"doctor 说 v3、库里 meta 写 4"的分裂（旧二进制会改它）。
				syncMetaVersion(out, db)
				// ⚠ 这里必须照样处理 --vacuum：删过索引/重建过派生层的库，空洞跟死表无关，
				// 而"没有死表"恰恰是常态（squash 之后的库都没有）。第一版在这里直接 return，
				// 于是 doctor 提示"跑 db compact --vacuum"而命令什么都不做。
				return vacuumNow()
			}
			for _, t := range found {
				fmt.Fprintf(out, "  %-22s %8d 行  %7d KB\n", t.name, t.rows, t.kb)
			}
			fmt.Fprintf(out, "合计 %d 张 · %d 行 · %d KB\n", len(found), totalRows, totalKB)
			if dry {
				fmt.Fprintln(out, "（--dry：未删表）")
				return nil
			}
			if totalRows > 0 {
				fmt.Fprintf(out, "⚠ 这些表里还有 %d 行数据 —— 确认不是你手写进去的再删\n", totalRows)
			}
			// 外键顺序：先删引用方、再删被引用方（observations 引用了已删的 facts 时
			// SQLite 会报 "no such table: main.facts"）。删表期间临时关外键检查。
			if _, err := db.W().Exec(`PRAGMA foreign_keys = OFF`); err != nil {
				return err
			}
			for _, t := range found {
				if _, err := db.W().Exec(`DROP TABLE IF EXISTS "` + t.name + `"`); err != nil {
					return fmt.Errorf("删 %s: %w", t.name, err)
				}
			}
			if _, err := db.W().Exec(`PRAGMA foreign_keys = ON`); err != nil {
				return err
			}
			fmt.Fprintf(out, "已删 %d 张零引用表\n", len(found))
			// 删完之后这个库的形状就等于 squash 后的 schema，把 user_version 对齐，
			// 否则 doctor 会一直报"库比二进制新"（那是给"拷贝了别人的新库"准备的告警）。
			var left int
			for _, t := range deadTables {
				var one int
				if err := db.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = ?1`, t).Scan(&one); err == nil && one > 0 {
					left++
				}
			}
			if left == 0 {
				if _, err := db.W().Exec(fmt.Sprintf("PRAGMA user_version = %d", store.SchemaVersion)); err != nil {
					return err
				}
				fmt.Fprintf(out, "已把 user_version 对齐到 %d（形状与 squash 后的 schema 一致）\n", store.SchemaVersion)
				syncMetaVersion(out, db)
			}
			return vacuumNow()
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.BoolVar(&vacuum, "vacuum", false, "删完顺手 VACUUM（回收磁盘）")
	f.BoolVar(&dry, "dry", false, "只看有哪些死表、各多少行")
	return c
}

// dbRefillCmd 把被 inline 上限截断的长事件尾巴回填进 FTS（T2）。
//
// 为什么需要它（2026-12-01）：`doctor` 一直报"2100 条事件正文卡在 2048 字符：尾部没进 FTS"。
// 长轮次的答案常落在尾巴上，词法路因此永远看不见它；LongMemEval-S 实测 4096 就能把收益吃满
// （hit@3 +2、库 +0.2%），8192 以上无额外收益。
//
// 为什么不做成"改默认值 + 重建库"：改 InlineMax 只影响新入库的事件（hash 去重会跳过老事件），
// 重建整库要重读全部 transcript。这条命令只改事件正文与两张索引（fts/trgm 走触发器、cjk 手写），
// 不动 hash / 会话 / 笔记 / 页，幂等可重跑。
func dbRefillCmd() *cobra.Command {
	var dbPath string
	var max int
	var dry, yes bool
	c := &cobra.Command{
		Use:   "refill-inline",
		Short: "把被 inline 上限截断的长事件尾巴回填进 FTS（只加长，不删任何数据）",
		Long: `外置正文（event_blobs）里的完整原文重新截到 --max 字节后写回 events.text，
触发器和手动重写会同步 events_fts / events_trgm / events_cjk —— 于是尾巴上的词也进了词法路。

**只加长、不删数据**，可重复跑（已经够长的行会被跳过）；代价是库变大（实测 +0.2%）。
hash 基于旧 InlineMax 计算、这里不动它，所以老事件重读仍会被去重。

  mnemo db refill-inline --dry                 # 先看有多少条能加长、加多少字节
  mnemo db refill-inline --max 4096 --yes      # 真写（4096 已实测吃满收益）`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !dry && !yes {
				return fmt.Errorf("这会重写事件正文与三张 FTS 索引（无损但库会变大）：先 --dry 看量、再 --yes 确认")
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			rep, err := db.RefillInline(max, !dry)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "卡在旧上限的事件 %d 条，其中有外置正文 %d 条\n", rep.Truncated, rep.WithBlob)
			fmt.Fprintf(out, "可加长 %d 条（跳过 %d 条：blob 已裁掉或本来就完整），正文净增 %.1f KB\n",
				rep.Candidates, rep.Skipped, float64(rep.AddedBytes)/1024)
			if dry {
				fmt.Fprintln(out, "（--dry：没有写库）")
				return nil
			}
			fmt.Fprintf(out, "已写回 %d 条（events.text / events_fts / events_trgm / events_cjk 已同步）\n", rep.Refilled)
			fmt.Fprintln(out, "建议接着跑：mnemo bench sweep --dir bench/golden --save && mnemo doctor")
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.IntVar(&max, "max", 4096, "内联上限（字节）；4096 已实测吃满收益，8 KB 以上无额外收益")
	f.BoolVar(&dry, "dry", false, "只统计，不写库")
	f.BoolVar(&yes, "yes", false, "确认写库（不加 --dry 时必须显式确认）")
	return c
}
