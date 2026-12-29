package store

import (
	"database/sql"
	"fmt"
)

// slimDDL 把 events_trgm 那一套(虚拟表 + 三条触发器里的 trgm 语句)换成只维护 events_fts 的版本。
//
// 为什么要它:内嵌方(gah)只用中文/英文的词法召回,cjk(bigram) + fts 已经覆盖;
// events_trgm 在实测全库里占 234 MiB / 19.2%,而且每条事件写入要为它多切一遍三元组。
// 用户自己的库不适用这条路径(它有 needles/xling 评测在守 trgm 的召回收益),所以做成
// **显式选择**,不是默认。
//
// 实现方式:先删触发器,再删虚拟表,最后按去掉 trgm 语句的样子重建三条触发器 ——
// 顺序不能反(触发器在表消失后仍会尝试写它,插入会直接失败)。
const slimDrops = `
DROP TRIGGER IF EXISTS events_ai;
DROP TRIGGER IF EXISTS events_ad;
DROP TRIGGER IF EXISTS events_au;
DROP TABLE IF EXISTS events_trgm;
`

// slimTriggerAI / AD / AU 与 schema.sql 里的三条触发器逐句对应,只是去掉 trgm 的 INSERT。
//
// 写成三个常量而不是一段长文本再“按名字拆”（2026-12-13 审查 low）：拆分靠
// `blk[:IndexAny(blk, " \n")]`，块里没有空白时下标 -1 直接 panic —— 而这是包初始化期、
// 无 recover，整个二进制起不来；且以后往长文本里插一行含 “CREATE TRIGGER” 的注释就会被
// 切成假触发器，RepairSchema 会把它当真 DDL 装进用户的库。名字与 DDL 现在同一处登记。
const slimTriggerAI = `
CREATE TRIGGER events_ai AFTER INSERT ON events BEGIN
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
END;
`

const slimTriggerAD = `
CREATE TRIGGER events_ad AFTER DELETE ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
END;
`

const slimTriggerAU = `
CREATE TRIGGER events_au AFTER UPDATE OF text, text_norm ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
END;
`

// slimTriggers 三条按 schema.sql 的顺序拼接（一次性建出全部触发器）。
const slimTriggers = slimTriggerAI + slimTriggerAD + slimTriggerAU

// slimTriggersByName 按触发器名给 repair 用：瘦身库缺哪条就补**瘦身版**
// （装回原版 = 写入时 `no such table: events_trgm`，2026-12-12 审查）。
var slimTriggersByName = map[string]string{
	"events_ai": slimTriggerAI,
	"events_ad": slimTriggerAD,
	"events_au": slimTriggerAU,
}

// SlimIndex 删掉 events_trgm 与它的触发器,只留 events_fts + events_cjk(幂等)。
//
// **建库那一次调即可**,不必每次 Open 都调:成功后写了 meta 标记(index_slim=1),
// 函数开头见到它就短路返回 —— 那三步 DDL 之外还要跑 events_fts 的 integrity-check,
// 而 external-content 表的自检要扫全 events 比对索引。按旧契约每次启动都调 = 每次
// 进程启动付一次全表扫描(2026-12-12 审查)。只在怀疑被别的工具重建过时才重跑。
//
// 标记的另一个作用: schema 版本跳变时 repairSchemaRaw 见到 index_slim 就不再补建
// events_trgm —— 只看"对象在不在"的补缺会把一张永远不再被喂的空表修回来,
// HasTrgm 翻 true,体积收益变成错觉且不报错。
//
// **顺序:Open → SlimIndex → 建检索句柄(retrieve.New / mnemoapi.NewRecaller)。**
// 子串路要不要发,是 retrieve.New 探一次表存在性后缓存在 Recaller 上的;
// 先建 Recaller 再瘦身,那个句柄整个生命周期都带着 trgmTable=true 发必败查询,
// 且没有任何提示。已有句柄请重建一个再检索。
//
// 另外:DROP 表不会让文件变小,SQLite 只把页标记为可复用。要真把 234 MiB 吐回磁盘,
// 宿主得自己跑一次 `VACUUM`(代价:整库重写+需要两倍盘)。
//
// **回滚**(把 trgm 请回来;index_slim 是单向标记,没有 un-slim 子命令,照下面四步做):
//
//	DELETE FROM meta WHERE key='index_slim';
//	DROP TRIGGER events_ai; DROP TRIGGER events_ad; DROP TRIGGER events_au;
//	mnemo db repair                                          -- 按 schema.sql 补回 events_trgm + 原版触发器
//	INSERT INTO events_trgm(events_trgm) VALUES('rebuild');  -- 从 events 重灌三元组索引
//
// 三条触发器**必须先删**:db repair 只补缺、不改已有对象的形状,留着瘦身版触发器的话
// events_trgm 建回来也永远不进料(子串路恒空且不报错)。反序执行就会得到这个假象。
func (d *DB) SlimIndex() error {
	if d.ro || d.w == nil {
		// 统一成 ErrReadOnly（同包写方法同一个口径），附上「需要读写连接」的成因
		return fmt.Errorf("SlimIndex: %w（需要读写连接）", ErrReadOnly)
	}
	// 已瘦身就什么都不做（见上面的注释：这是 Open 路径上的常见调用）。
	// “已瘦身”包括三条触发器都在且都是无 trgm 版：只判表的话，丢了一条触发器之后
	// 这里会一直短路，而写入会持续失败（repair 装回的是写 trgm 的原版）。
	if mark, merr := d.MetaGet(slimMarkerKey); merr == nil && mark == "1" {
		if intact, ierr := slimShapeIntact(d.w); ierr == nil && intact {
			return nil
		}
	}
	// 三步 DDL + 标记放同一个事务：中途失败时库不能停在“删了表但没有标记”的形状 ——
	// 那正是要防的状态（版本跳变时 repair 会补一张永不进料的黑洞表）。
	tx, err := d.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(slimDrops); err != nil {
		return fmt.Errorf("SlimIndex 删 trgm 对象: %w", err)
	}
	if _, err := tx.Exec(slimTriggers); err != nil {
		return fmt.Errorf("SlimIndex 重建触发器: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES(?1, '1')
		ON CONFLICT(key) DO UPDATE SET value = '1'`, slimMarkerKey); err != nil {
		return fmt.Errorf("SlimIndex 写标记: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("SlimIndex 提交: %w", err)
	}
	// 让 FTS5 表结构自检一次:漏了触发器在这里就会炸,而不是等第一次写入才炸。
	// 放在提交之后：integrity-check 会扫全表，没必要抱着写事务跑。
	if _, err := d.w.Exec("INSERT INTO events_fts(events_fts) VALUES('integrity-check')"); err != nil {
		return fmt.Errorf("SlimIndex 后 integrity-check: %w", err)
	}
	return nil
}

// slimMarkerKey 标记"这个库是故意瘦身的"(见 SlimIndex / missingObjectsRaw)。
const slimMarkerKey = "index_slim"

// HasTrgm 报告 events_trgm 是否还在(测试与 doctor 用)。
//
// 返回 error 而不是把错归 false:这个函数是内嵌方的**契约断言**(必须为 false),
// 句柄坏了也返回 false 的话断言就成了空转(2026-12-12 审查)。
func (d *DB) HasTrgm() (bool, error) {
	q := d.R()
	if q == nil {
		return false, fmt.Errorf("HasTrgm: 库句柄未打开(只读连接也没拿到)")
	}
	return hasTrgmTable(q)
}

// hasTrgmTable 库里还有 events_trgm 吗（ensureSchema 阶段只有 *sql.DB，所以不走 HasTrgm）。
//
// 谓词只此一份（2026-12-13 审查）：HasTrgm 以前不带 type，这里带 type='table'，同一个库
// 两份判定可以各说各话。fts5 虚表下两者等价，但不该靠“当前恰好等价”维持。
//
// 错误必须如实返回：“查不了”≠“没表”—— 拒回 false 会让调用方静默跳过本该做的回填，
// 还把版本印记推进到新值，下次也不再重试（2026-12-12 审查）。
func hasTrgmTable(db *sql.DB) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='events_trgm'`).Scan(&n); err != nil {
		return false, fmt.Errorf("查 events_trgm 是否存在: %w", err)
	}
	return n > 0, nil
}

// slimShapeIntact 瘦身形状完整吗：events_trgm 不在，且三条 events_* 触发器都是**无 trgm 版**。
//
// 触发器要查 SQL 而不是只看名字：repair 会把缺的那条装回**写 trgm 的原版** ——
// 名字一样，但之后每次写入都报 `no such table: events_trgm`（2026-12-12 审查）。
func slimShapeIntact(db *sql.DB) (bool, error) {
	has, err := hasTrgmTable(db)
	if err != nil || has {
		return false, err
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master
		WHERE type='trigger' AND name IN ('events_ai','events_ad','events_au')
		  AND sql NOT LIKE '%events_trgm%'`).Scan(&n); err != nil {
		return false, fmt.Errorf("查瘦身触发器: %w", err)
	}
	return n == 3, nil
}
