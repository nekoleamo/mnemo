// Package store 负责 mnemo 的 SQLite 建库、连接与事件读写。
package store

import (
	"database/sql"
	_ "embed"
	"fmt"
	"path/filepath"
	"strings"
)

// SchemaVersion 当前 schema 版本。
//
// # 单一 schema（2026-11-30 定案，替代原来的 14 个 schema_vN.sql）
//
// 真相只有一份：`schema.sql`。升级存量库不靠"重放历史脚本"，靠**幂等对齐**：
//
//  1. 新表 / 视图 / 索引 / 触发器 —— 已经在 schema.sql 里写好了，`repairSchemaRaw`
//     会比对 sqlite_master 把缺的补建出来（机制与测试都在 schemadrift.go，2026-11-26 事故后就有）；
//  2. 新增**列** —— SQLite 没有 `ADD COLUMN IF NOT EXISTS`，所以必须在下面的
//     `ensureColumns` 清单里加一行（幂等，表不存在或列已存在都跳过）；
//  3. 改已有结构（重建 FTS、改触发器定义、回填数据）—— 写成 Go 里的一次性函数，
//     跑完写一个 `meta` 标记（`finishTextNorm` 就是这个模式），不要试图塞进 ensureColumns。
//
// 换句话说：**改 schema = 改 schema.sql + 改 ensureColumns（或加一次性 fixup）+ SchemaVersion++**。
// 为什么可以这么干（以及以前为什么不行）：这条路 2026-11-25 之前走过一次、后来放弃，
// 理由是"发布之后老库必须能升"。现在的前提变了：仓库未公开、没有外部使用者的库，
// 唯一需要兼容的起点是**上一个内部版本**（测试里那份 `testdata/schema_v14_release.sql`）。
// 保住这一条就够 —— 每次改 schema 时把 fixture 换成"上一版的 schema.sql"，升级测试就会盯着你。
//
// 版本号还在（`PRAGMA user_version` + `meta.schema_version`）：它不再是"走第几段脚本"的
// 游标，而是"这份库对齐到哪一版"的标记。库比代码新（v > SchemaVersion）时一律不动。
//
// # 版本历史
//
// v14（2026-11-29，v0.1.0 之后的第一版）：文档层 heading/text_rel、实体/提及/关系三表、
// project_raw 回滚三列 —— A/B 两条线共用的一次迁移，只加结构不改数据。
//
// v15（2026-11-30）：note_links 加 origin/evidence/why/stale —— 关系提到写路径。
// B2 四轮实验证明事后从摘要里挖关系密度上不去（换素材 0.35→0.10 即崩），
// 而库里唯一那条写时声明的边（notes.superseded_by）成本 0、精度 100%。
//
// v16（2026-11-30）：bench_results 加 r8 —— 多证据覆盖率 R@8 落库。
// 以前它只打印、不进趋势，而它正是“平均只读到 65% 证据”这个新盲区的唯一指标。
//
// v17（2026-12-01）：bench_results 加 project —— 记下这次评测用的是哪个 project 口径
// （线上 CLI/MCP/inject 用 cwd 的目录名，旧 bench 用空串；实测 notes-20 hit@1 差 2 条）。
//
// v23（2026-12-08）：bench_results 加 rerank_state / rerank_degraded —— 重排是纯重排器
// （只动 @1 不动 @8），它的在/不在与“整批降级几次”以前从来不落库，
// 外部基准那几次归因只能靠猜（纪律③）。
//
// v24（2026-12-17）：query_log 加 skip_reason —— 探针输入预过滤（任务卡 20261217-0056 阶段 1）：
// 拦下的输入不发召回查询，但**必须留痕** —— 没有这一列，"过滤了多少、滤掉的是什么形状"
// 只能靠 feedback.jsonl 的临时文件，复量窗口一到就没人能对着账。
//
// v25（2026-12-29）：bench_results 加 embed_model —— 成绩的代次键（db_snapshot + embed_model）
// 以前只有 db_snapshot 一半；这一列当时是在写路径临时补的（ensureBenchEmbedModelColumn），
// 不合 schema.go 顶部那条约定，现归位到 schema.sql + ensureColumns。
//
// v26（2026-12-31）：events_trgm 覆盖谓词扩为「≤500 字符 ∪ kind IN ('tool_result','summary')」——
// 否则超 500 字的压缩摘要永远不进子串路（静默不可召回）。旧库的触发器定义不会自己变
// （repairSchemaRaw 只补缺），所以带一个一次性步骤 rebuildTrgmV26 重灌。
//
// v27（2027-01-02）：query_log 加 near_miss（只存 sid+score 的近失候选）与 echo_blocked
// （回声抑制挡下的候选条数）；新增 note_usage 表（per-note 近 30 天使用统计，shadow 零行为）。
const SchemaVersion = 27

// trgmWhere events_trgm 的覆盖谓词（唯一口径，v26）。
//
// 用两列名字拼：触发器里是 new.text_norm/new.kind（or old.…），回填/重灌是裸列名。
// schema.sql 三条触发器里的文本必须与它逐字一致 —— trgm_filter_test 的 TestTrgmPredicateSingleSource 钉住。
func trgmWhere(textNormCol, kindCol string) string {
	return fmt.Sprintf("length(%s) <= 500 OR %s IN ('tool_result','summary')", textNormCol, kindCol)
}

// schemaSQL 建库脚本（唯一完整基线；空库直接应用它，存量库靠 ensureColumns 对齐）。
//
//go:embed schema.sql
var schemaSQL string

// SchemaSQL 返回建库脚本原文（测试与 init 命令用）。
func SchemaSQL() string { return schemaSQL }

// ensureSchema 把打开的库对齐到 SchemaVersion。
//
// 三条分支，只有中间那条会动库：
//   - v == 0：空库，直接应用 schema.sql（带版本号）；
//   - v == SchemaVersion：already there，什么都不做（这是每次 recall 的常态，必须便宜）；
//   - v < SchemaVersion：备份快照 → 幂等对齐（加列 + 补缺对象）→ 推进版本号。
//     v > SchemaVersion 是"库比代码新"，直接放行。
func ensureSchema(db *sql.DB, dbPath string) error {
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("读 user_version: %w", err)
	}
	if v == 0 {
		if _, err := db.Exec(SchemaSQL()); err != nil {
			return fmt.Errorf("应用 schema: %w", err)
		}
		return nil
	}
	if v > SchemaVersion {
		return nil // 库比代码新：不动它
	}
	if v < SchemaVersion {
		// 只有在**版本号确实要变**时才快照：已经对齐的库不该每次打开都付一次 VACUUM。
		//
		// 2026-11-29 修：这里以前是不加判断地调 —— 于是**每次写路径打开**（recall / note ls /
		// fact build / bench eval…）都对整库做一次 `VACUUM INTO`，在 879 MB 的库上每次多 ~1.6 s
		// 并写出 879 MB 的新备份、删掉旧备份。注释写的是对的、代码是错的（这个洞藏了很久，
		// 因为"慢 1.6 秒"看起来像 SQLite 打开大库的正常成本）。
		if _, err := preMigrationBackup(db, dbPath, v); err != nil {
			return err
		}
	}

	if v < SchemaVersion {
		// 对齐（幂等，跑两遍与跑一遍结果一致 —— 这决定了"中途失败下次重来"是安全的）：
		//   加列靠 ensureColumns 的清单，建对象靠 schema.sql 与 sqlite_master 的差集。
		//
		// **只在换版本时跑**：v == SchemaVersion 是每次 recall/写入的常态，而 repairSchemaRaw
		// 要把整个 schema.sql 应用到内存库再比 sqlite_master，不是毫秒级的开销。
		// 同版本的漂移（手改库、从旧备份恢复）交给 `mnemo doctor` / `mnemo db repair` ——
		// 那两处本来就跑同一套 MissingObjects 检查，且不允许静默。
		if err := ensureColumns(db); err != nil {
			return err
		}
		if _, err := repairSchemaRaw(db); err != nil {
			return fmt.Errorf("补建 schema.sql 里缺的对象: %w", err)
		}
		// v26 的数据步骤：改的是**已存在触发器**的定义（repair 只补缺不改形状），所以要自己跑。
		if err := rebuildTrgmV26(db); err != nil {
			return fmt.Errorf("v26 重建 events_trgm 谓词: %w", err)
		}
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
			return fmt.Errorf("写 user_version: %w", err)
		}
		if _, err := db.Exec(`INSERT INTO meta(key, value) VALUES('schema_version', ?1)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, fmt.Sprint(SchemaVersion)); err != nil {
			return fmt.Errorf("写 meta.schema_version: %w", err)
		}
	}

	// v6 的数据步骤在 Go 里（text_norm 必须用 unicode 归一化，SQL 做不到）。
	// 幂等：完成后写 meta.text_norm_version，后续打开直接跳过（一次 MetaGet 的开销）。
	if err := finishTextNorm(db); err != nil {
		return fmt.Errorf("v6 回填 text_norm: %w", err)
	}
	// v15 的数据步骤：把历史 judged 边的 origin 补对（见函数注释）。
	if err := fixNoteLinkOrigin(db); err != nil {
		return fmt.Errorf("v15 回填 note_links.origin: %w", err)
	}
	// v16 的数据步骤：bench_results 里“相对路径 / 绝对路径”混存的行收成一份。
	if err := dedupeBenchSetPaths(db); err != nil {
		return fmt.Errorf("v16 收拢 bench_results.set_path: %w", err)
	}
	// P5① 的数据步骤：sync_tombstones.text 只留认领键 hash，不再留被删笔记正文
	// （否则“删了”的正文会永久留库并随 sync export 反复外发）。幂等，跑完写 meta 标记。
	if err := clearTombstoneText(db); err != nil {
		return fmt.Errorf("抹掉 sync_tombstones 里的被删正文: %w", err)
	}
	return nil
}

// clearTombstoneText 抹掉存量墓碑里的被删笔记正文（只留 text_hash）。
//
// 为什么不是 v27 迁移：schema.sql 的 PRAGMA user_version 本轮不在 scope，不能升号；
// 而正文留在库里是个隐私/外发问题，不能等下一版。做法同 finishTextNorm：
// 幂等 + meta 标记，首次打开跑一次 UPDATE，之后一次 MetaGet 就跳过。
func clearTombstoneText(db *sql.DB) error {
	if hasMetaRaw(db, "tombstone_text_cleared") {
		return nil
	}
	if !tableExists(db, "sync_tombstones") {
		return nil
	}
	if _, err := db.Exec(`UPDATE sync_tombstones SET text = '' WHERE text <> ''`); err != nil {
		return err
	}
	return setMetaRaw(db, "tombstone_text_cleared", "1")
}

// rebuildTrgmV26 v26 的一次性数据步骤：events_trgm 谓词扩成「≤500 ∪ tool_result ∪ summary」。
//
// 为什么不能用 repairSchemaRaw 做完：它只补**缺失**对象，触发器名字没变就不动 —— 旧库会永远
// 停在「≤500 ∪ tool_result」，而新入库的压缩摘要（常常 >500 字）静默不进子串路。
// 做法：删掉三条触发器 → repairSchemaRaw 按 schema.sql（瘦身库按瘦身版）重建 → 重灌 trgm。
// 幂等：跑完写 meta.trgm_summary_v26=1。瘦身库没有 events_trgm，只需要重建瘦身触发器。
func rebuildTrgmV26(db *sql.DB) error {
	if hasMetaRaw(db, "trgm_summary_v26") {
		return nil
	}
	if _, err := db.Exec(`DROP TRIGGER IF EXISTS events_ai;
		DROP TRIGGER IF EXISTS events_ad;
		DROP TRIGGER IF EXISTS events_au;`); err != nil {
		return err
	}
	if _, err := repairSchemaRaw(db); err != nil {
		return err
	}
	trgmOK, err := hasTrgmTable(db)
	if err != nil {
		return err
	}
	if trgmOK {
		if _, err := db.Exec(`INSERT INTO events_trgm(events_trgm) VALUES('delete-all')`); err != nil {
			return err
		}
		if _, err := db.Exec(`INSERT INTO events_trgm(rowid, text_norm)
			SELECT id, text_norm FROM events WHERE ` + trgmWhere("text_norm", "kind")); err != nil {
			return err
		}
	}
	return setMetaRaw(db, "trgm_summary_v26", "1")
}

// dedupeBenchSetPaths v16 的数据修复：同一个评测集只留一套行。
//
// 背景：`bench eval --save` 早期存的是命令行里给的 set_path（可能是相对路径），
// 后期改成绝对路径 —— 两种键指向同一个文件，`doctor` 就把它当两套集、各自报一条成绩
// （实测 2026-12-01 盘上就有一对 needles-950.jsonl 同时出现绝对/相对两行）。
//
// 只删“同 basename 且有绝对路径同行”的相对路径行；全部是相对/同为相对的旧库不动。
// 幂等：跑完写 meta.bench_set_path_v16。
func dedupeBenchSetPaths(db *sql.DB) error {
	var v string
	_ = db.QueryRow(`SELECT COALESCE((SELECT value FROM meta WHERE key = 'bench_set_path_v16'), '')`).Scan(&v)
	if v == "1" {
		return nil
	}
	if !tableExists(db, "bench_results") {
		return nil
	}
	rows, err := db.Query(`SELECT DISTINCT set_path FROM bench_results`)
	if err != nil {
		return err
	}
	absBase := map[string]bool{}
	var relative []string
	for rows.Next() {
		var p string
		if rows.Scan(&p) != nil {
			continue
		}
		if strings.HasPrefix(p, "/") {
			absBase[filepath.Base(p)] = true
		} else {
			relative = append(relative, p)
		}
	}
	rows.Close()
	for _, p := range relative {
		if !absBase[filepath.Base(p)] {
			continue
		}
		if _, err := db.Exec(`DELETE FROM bench_results WHERE set_path = ?`, p); err != nil {
			return err
		}
	}
	_, err = db.Exec(`INSERT INTO meta(key, value) VALUES('bench_set_path_v16', '1')
		ON CONFLICT(key) DO UPDATE SET value = '1'`)
	return err
}

// fixNoteLinkOrigin v15 的数据修复：v15 之前写的 `contradicts`/`compatible` 边在加列时
// 被默认成了 'lexical'，但那两类**只可能是模型判的**（零模型只产 related/duplicates）。
// 不补的话 `note links <id>` 会把模型判定显示成普通相似度边，将来任何按 origin 过滤
// 的逻辑（比如“只信人声明的”）也会误判它们。
//
// 幂等：跑完写 `meta.note_link_origin_v15`，后续打开一次查询就跳过。
func fixNoteLinkOrigin(db *sql.DB) error {
	var v string
	_ = db.QueryRow(`SELECT COALESCE((SELECT value FROM meta WHERE key = 'note_link_origin_v15'), '')`).Scan(&v)
	if v == "1" {
		return nil
	}
	if !tableExists(db, "note_links") {
		return nil
	}
	if _, err := db.Exec(`UPDATE note_links SET origin = 'judged'
		WHERE origin = 'lexical' AND kind IN ('contradicts','compatible')`); err != nil {
		return err
	}
	_, err := db.Exec(`INSERT INTO meta(key, value) VALUES('note_link_origin_v15', '1')
		ON CONFLICT(key) DO UPDATE SET value = '1'`)
	return err
}

// ensureColumns 全部"加列"步骤（幂等：表不存在或列已存在都跳过）。
//
// **每次改 schema 加列，就往这里加一行**，同时：
//   - schema.sql 里对应的 CREATE TABLE 也要有这一列（两条路径必须等价，测试盯着）；
//   - 把 testdata/schema_v14_release.sql 换成"改动前的 schema.sql"（升级测试的起点）。
//
// 为什么不用自动对账（读 CREATE TABLE 文本、解析列定义、自动 ALTER）：解析 SQLite 的
// 建表语句要处理内联约束/逗号出现在括号里/生成列，写错了是"静默少一列"；
// 而手写清单 + 两条测试（清单里的列必须在新库里存在、上一版库升级后列集合必须与新建库一致）
// 已经把"忘记加一行"这件事逼到红灯上。
// columnStep 一条“加列”步骤。
type columnStep struct{ table, column, ddl string }

// columnSteps 全部加列步骤（测试会遍历它，确认每一列在 schema.sql 建的新库里也存在）。
func columnSteps() []columnStep {
	return []columnStep{
		// v8
		{"cards", "lead", `ALTER TABLE cards ADD COLUMN lead TEXT NOT NULL DEFAULT ''`},
		// v12
		{"facts", "valid_at", `ALTER TABLE facts ADD COLUMN valid_at INTEGER NOT NULL DEFAULT 0`},
		{"facts", "invalid_at", `ALTER TABLE facts ADD COLUMN invalid_at INTEGER NOT NULL DEFAULT 0`},
		{"notes", "importance", `ALTER TABLE notes ADD COLUMN importance REAL NOT NULL DEFAULT 0.5`},
		// v13
		{"sessions", "facts_at", `ALTER TABLE sessions ADD COLUMN facts_at INTEGER NOT NULL DEFAULT 0`},
		// v14
		{"doc_chunks", "heading", `ALTER TABLE doc_chunks ADD COLUMN heading TEXT NOT NULL DEFAULT ''`},
		{"doc_chunks", "text_rel", `ALTER TABLE doc_chunks ADD COLUMN text_rel TEXT NOT NULL DEFAULT ''`},
		{"facts", "project_raw", `ALTER TABLE facts ADD COLUMN project_raw TEXT`},
		{"notes", "project_raw", `ALTER TABLE notes ADD COLUMN project_raw TEXT`},
		{"cards", "project_raw", `ALTER TABLE cards ADD COLUMN project_raw TEXT`},
		// v15
		{"note_links", "origin", `ALTER TABLE note_links ADD COLUMN origin TEXT NOT NULL DEFAULT 'lexical'`},
		{"note_links", "evidence", `ALTER TABLE note_links ADD COLUMN evidence TEXT NOT NULL DEFAULT ''`},
		{"note_links", "why", `ALTER TABLE note_links ADD COLUMN why TEXT NOT NULL DEFAULT ''`},
		{"note_links", "stale", `ALTER TABLE note_links ADD COLUMN stale INTEGER NOT NULL DEFAULT 0`},
		// v16
		{"bench_results", "r8", `ALTER TABLE bench_results ADD COLUMN r8 REAL`},
		// v17
		{"bench_results", "project", `ALTER TABLE bench_results ADD COLUMN project TEXT NOT NULL DEFAULT ''`},
		// v18
		{"notes", "quote", `ALTER TABLE notes ADD COLUMN quote TEXT NOT NULL DEFAULT ''`},
		{"notes", "verified_at", `ALTER TABLE notes ADD COLUMN verified_at INTEGER NOT NULL DEFAULT 0`},
		// v19
		{"notes", "source_foreign", `ALTER TABLE notes ADD COLUMN source_foreign INTEGER NOT NULL DEFAULT 0`},
		// v20 —— 成绩归因：没有这四列，成绩单只说"多少"不说"谁跑的、跑在哪"，
		// 而 2026-12-06 复核时正是靠这三个问题才发现"文档一套数、库内一套数、真机一套行为"。
		{"bench_results", "mnemo_version", `ALTER TABLE bench_results ADD COLUMN mnemo_version TEXT NOT NULL DEFAULT ''`},
		{"bench_results", "build_commit", `ALTER TABLE bench_results ADD COLUMN build_commit TEXT NOT NULL DEFAULT ''`},
		{"bench_results", "bin_path", `ALTER TABLE bench_results ADD COLUMN bin_path TEXT NOT NULL DEFAULT ''`},
		{"bench_results", "db_snapshot", `ALTER TABLE bench_results ADD COLUMN db_snapshot TEXT NOT NULL DEFAULT ''`},
		// v21 —— 查询入口（cli / mcp / hook / skill）：没有这一列，"模型从不主动查"与
		// "主动查的都走 MCP、只是没记"永远分不开（本机实测 767 次注入 vs 22 次主动查询）。
		{"query_log", "entrance", `ALTER TABLE query_log ADD COLUMN entrance TEXT NOT NULL DEFAULT ''`},
		// v22 —— 父会话：wf 子会话的 transcript 在 ~/.pi/agent/local/wf/sessions/**，
		// 它们的 cwd 常是 worktree/临时目录，不建父子边就既归不了项目、也沿不了链。
		{"sessions", "parent_id", `ALTER TABLE sessions ADD COLUMN parent_id TEXT NOT NULL DEFAULT ''`},
		// v23 —— 重排口径（纪律③）：off/on-local/on-remote + 本次降级次数。
		{"bench_results", "rerank_state", `ALTER TABLE bench_results ADD COLUMN rerank_state TEXT NOT NULL DEFAULT ''`},
		{"bench_results", "rerank_degraded", `ALTER TABLE bench_results ADD COLUMN rerank_degraded INTEGER NOT NULL DEFAULT 0`},
		// v24 —— 探针输入预过滤的留痕（空 = 这条查询真的发出去了）。
		{"query_log", "skip_reason", `ALTER TABLE query_log ADD COLUMN skip_reason TEXT NOT NULL DEFAULT ''`},
		// v25 —— 成绩的代次键补上 embedding 模型口径（空串 = 不可归因）。
		{"bench_results", "embed_model", `ALTER TABLE bench_results ADD COLUMN embed_model TEXT NOT NULL DEFAULT ''`},
		// v27 —— 近失候选（只带 sid+score）与回声抑制计数（只记数量）。
		{"query_log", "near_miss", `ALTER TABLE query_log ADD COLUMN near_miss TEXT NOT NULL DEFAULT ''`},
		{"query_log", "echo_blocked", `ALTER TABLE query_log ADD COLUMN echo_blocked INTEGER NOT NULL DEFAULT 0`},
	}
}

func ensureColumns(db *sql.DB) error {
	for _, c := range columnSteps() {
		if !tableExists(db, c.table) {
			continue // 老库可能还没有这张表（它属于更晚的版本，schema.sql 那边会建）
		}
		if err := ensureColumn(db, c.table, c.column, c.ddl); err != nil {
			return fmt.Errorf("加列 %s.%s: %w", c.table, c.column, err)
		}
	}
	return nil
}

// tableExists 表在不在（建库/加列前的幂等判断都用它）。
func tableExists(db *sql.DB, name string) bool {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?1`, name).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// ensureColumn 幂等加列（表已有该列就跳过）。
//
// 为什么不放进 schema.sql：SQLite 没有 ADD COLUMN IF NOT EXISTS，而"表已有列、user_version
// 还是旧的"这种状态真实存在（测试 fixture、手改过库、从备份恢复）。纯 SQL 会直接报
// duplicate column。
func ensureColumn(db *sql.DB, table, column, ddl string) error {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec(ddl)
	return err
}
