package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestSlimIndex 瘦身索引:events_trgm 消失、写入仍可用、fts/cjk 仍能召回。
//
// 反向验证(做过):把 slimTriggers 里去掉 trgm 的三条触发器还原成 schema.sql 原版
// (仍然 INSERT events_trgm) ⇒ 插入直接报 "no such table: events_trgm",本条转红。
func TestSlimIndex(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "slim.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if has, err := db.HasTrgm(); err != nil || !has {
		t.Fatalf("默认 schema 应带 events_trgm(否则这条用例测不到东西): has=%v err=%v", has, err)
	}
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("SlimIndex: %v", err)
	}
	if has, err := db.HasTrgm(); err != nil || has {
		t.Fatalf("瘦身后不该再有 events_trgm: has=%v err=%v", has, err)
	}
	// 写入路径必须照常(触发器已按无 trgm 版本重建)
	if err := db.UpsertSource(Source{ID: "t", Kind: "harness", Root: t.TempDir()}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "t", StartedAt: NowMS()}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	if _, err := db.InsertEvents([]EventRow{
		{SessionID: "s1", TS: NowMS(), Role: "user", Kind: "message", Text: "沙箱校验为什么不生效"},
	}); err != nil {
		t.Fatalf("瘦身后写入失败: %v", err)
	}
	// 词法路仍可查(SQL 直验,不经过 retrieve):
	// 中文走 events_cjk(bigram 预切),英文走 events_fts(unicode61 不切中文,所以别拿中文去 MATCH fts)。
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_cjk WHERE text_bigram MATCH ?`, `"`+Bigrams("沙箱校验")+`"`).Scan(&n); err != nil {
		t.Fatalf("cjk 查询: %v", err)
	}
	if n == 0 {
		t.Fatalf("瘦身后 cjk 应仍能命中(events=%d cjk=%d)", count(t, db, "events"), count(t, db, "events_cjk"))
	}
	// 幂等:再调一次不报错
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("二次 SlimIndex: %v", err)
	}
	// 只读句柄拒绝
	ro, err := OpenRead(db.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := ro.SlimIndex(); err == nil {
		t.Fatal("只读句柄应拒绝 SlimIndex")
	}
}

// TestSlimIndexSurvivesSchemaRepair 版本号跳变（ensureSchema 会跑 repairSchemaRaw）不得把
// events_trgm 补回来：只按“对象在不在”补缺的话，瘦身库会被塞一张永远不再被喂的空表，
// HasTrgm 翻 true、体积收益变成错觉且全程不报错（2026-12-12 审查）。
func TestSlimIndexSurvivesSchemaRepair(t *testing.T) {
	p := filepath.Join(t.TempDir(), "slim.db")
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("SlimIndex: %v", err)
	}
	// 把版本号退回一版：下一次 Open 会走 ensureSchema 的 v < SchemaVersion 分支
	if _, err := db.W().Exec(`UPDATE meta SET value = '0' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion-1)); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db2, err := Open(p)
	if err != nil {
		t.Fatalf("重开（版本跳变）: %v", err)
	}
	defer db2.Close()
	if has, err := db2.HasTrgm(); err != nil || has {
		t.Fatalf("版本跳变后 events_trgm 被补回来了（index_slim 标记没生效）: has=%v err=%v", has, err)
	}
	// 写入仍要能走（触发器还是瘦身版）：建好外键再插，错误必须真实转红。
	if err := db2.UpsertSource(Source{ID: "t", Kind: "harness", Root: t.TempDir()}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
	if err := db2.UpsertSession(SessionRow{ID: "s1", SourceID: "t", StartedAt: NowMS()}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	n, err := db2.InsertEvents([]EventRow{{SessionID: "s1", TS: NowMS(), Text: "沙箱校验为什么不生效"}})
	if err != nil || n == 0 {
		t.Fatalf("瘦身库重开后的写入必须照常: n=%d err=%v", n, err)
	}
}

// TestSlimIndexSkipsWhenAlreadySlim 已瘦身时再调必须短路：那三步 DDL 之后还要跑
// events_fts 的 integrity-check（external-content 表要扫全 events 比对索引），
// 宿主按旧契约在每次 Open 里调就等于每次启动付一次全表扫描（2026-12-12 审查）。
// 观察点用 PRAGMA schema_version：DDL（哪怕内容一样）会 bump 它，短路则不动。
func TestSlimIndexSkipsWhenAlreadySlim(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "slim.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SlimIndex(); err != nil {
		t.Fatal(err)
	}
	var before, after int
	if err := db.R().QueryRow(`PRAGMA schema_version`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("第二次 SlimIndex: %v", err)
	}
	if err := db.R().QueryRow(`PRAGMA schema_version`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("已瘦身的库再调不应跑 DDL（schema_version %d → %d）：说明又扫了一遍全表", before, after)
	}
	// 表被别的工具重建回来时仍要真干活：标记在，但表在 → 不允许短路。
	if _, err := db.W().Exec(`CREATE TABLE events_trgm(x)`); err != nil {
		t.Fatal(err)
	}
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("表被重建后应能重新瘦身: %v", err)
	}
	if has, err := db.HasTrgm(); err != nil || has {
		t.Fatalf("重建的表应被重新删掉: has=%v err=%v", has, err)
	}
}

// TestSlimIndexRepairRestoresSlimTriggers 瘦身库丢了一条触发器后：
// ① RepairSchema 必须补成**瘦身版**（原版会写 events_trgm → `no such table`）；
// ② 重开时 SlimIndex 不能短路（短路条件要包括“三条触发器都在且无 trgm”）。
func TestSlimIndexRepairRestoresSlimTriggers(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "slim.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("SlimIndex: %v", err)
	}
	for _, drop := range []string{"events_ai", "events_au"} {
		if _, err := db.W().Exec("DROP TRIGGER " + drop); err != nil {
			t.Fatal(err)
		}
		if _, err := db.RepairSchema(); err != nil {
			t.Fatalf("RepairSchema(%s): %v", drop, err)
		}
		// 写入必须照常：补回来的是瘦身版，不碰 events_trgm
		if err := db.UpsertSource(Source{ID: "t", Kind: "harness", Root: t.TempDir()}); err != nil {
			t.Fatalf("%s 修复后 UpsertSource: %v", drop, err)
		}
		if err := db.UpsertSession(SessionRow{ID: "s-" + drop, SourceID: "t", StartedAt: NowMS()}); err != nil {
			t.Fatalf("%s 修复后 UpsertSession: %v", drop, err)
		}
		n, err := db.InsertEvents([]EventRow{{SessionID: "s-" + drop, TS: NowMS(), Text: "沙箱校验为什么不生效"}})
		if err != nil || n == 0 {
			t.Fatalf("%s 修复后写入失败（触发器被装回写 trgm 的原版？）: n=%d err=%v", drop, n, err)
		}
	}
}

// TestSlimIndexRepairsMissingTriggerOnRerun 触发器丢了而没人跑 RepairSchema 时，SlimIndex 自己
// 也不能短路：短路条件只看“表在不在”的话，丢了一条触发器之后每次 Open 都 return nil，
// 写入持续失败却没有任何地方会修（2026-12-12 审查）。观察点用 PRAGMA schema_version：
// 真干活会重跑 DDL 并 bump 它。
func TestSlimIndexRepairsMissingTriggerOnRerun(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "slim.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SlimIndex(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`DROP TRIGGER events_ai`); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := db.R().QueryRow(`PRAGMA schema_version`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("触发器缺失时 SlimIndex: %v", err)
	}
	var after int
	if err := db.R().QueryRow(`PRAGMA schema_version`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Fatalf("触发器缺失时 SlimIndex 仍短路了（schema_version %d 未变）：写入会一直失败", before)
	}
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master
		WHERE type='trigger' AND name='events_ai' AND sql NOT LIKE '%events_trgm%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("events_ai 应被重建为瘦身版（不写 trgm），实际匹配 %d 条", n)
	}
	// 写完必须照常（补回来的是瘦身版）。
	if err := db.UpsertSource(Source{ID: "t", Kind: "harness", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "t", StartedAt: NowMS()}); err != nil {
		t.Fatal(err)
	}
	if n, err := db.InsertEvents([]EventRow{{SessionID: "s1", TS: NowMS(), Text: "沙箱校验为什么不生效"}}); err != nil || n == 0 {
		t.Fatalf("修回触发器后写入失败: n=%d err=%v", n, err)
	}
}

// TestSlimIndexRollback 钉住 SlimIndex 注释里写的回滚四步：删标记 → 删瘦身触发器 →
// db repair 补回原版表/触发器 → rebuild 重灌三元组。手写文档不锁行为，改了 schema 或
// 触发器形状后这段恢复步骤会静默失效（2026-12-12 审查）。
func TestSlimIndexRollback(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "slim.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SlimIndex(); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSource(Source{ID: "t", Kind: "harness", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "t", StartedAt: NowMS()}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TS: NowMS(), Text: "沙箱校验为什么不生效"}}); err != nil {
		t.Fatal(err)
	}
	// ① 删标记（顺序无所谓，但要和注释一致）
	if _, err := db.W().Exec(`DELETE FROM meta WHERE key = 'index_slim'`); err != nil {
		t.Fatal(err)
	}
	// ② 删瘦身触发器：db repair 只补缺、不改形状，留着它们三元组永远不进料
	for _, name := range []string{"events_ai", "events_ad", "events_au"} {
		if _, err := db.W().Exec("DROP TRIGGER " + name); err != nil {
			t.Fatal(err)
		}
	}
	// ③ 补回 events_trgm + 原版触发器
	if _, err := db.RepairSchema(); err != nil {
		t.Fatalf("RepairSchema: %v", err)
	}
	if has, err := db.HasTrgm(); err != nil || !has {
		t.Fatalf("回滚后 events_trgm 应回来: has=%v err=%v", has, err)
	}
	// ④ 从 events 重灌三元组索引
	if _, err := db.W().Exec(`INSERT INTO events_trgm(events_trgm) VALUES('rebuild')`); err != nil {
		t.Fatalf("rebuild events_trgm: %v", err)
	}
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_trgm`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("rebuild 后 events_trgm 仍为空：回滚步骤跑不通")
	}
	// 原版触发器在岗：新写入也要进三元组
	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TS: NowMS(), Text: "回滚之后再写一条"}}); err != nil {
		t.Fatalf("回滚后写入失败（触发器没补回原版？）: %v", err)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_trgm`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 1 {
		t.Fatal("新写入没进 events_trgm（触发器仍是瘦身版）")
	}
}

// TestHasTrgmTablePropagatesError 探不到与没表必须区分：吞错归为 false 会让回填静默
// 跳过 events_trgm 的重灌，还把 meta.text_norm_version 推进到新值 —— 子串索引停在旧口径、
// 永不重试也不报错（2026-12-12 审查）。
func TestHasTrgmTablePropagatesError(t *testing.T) {
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if ok, herr := hasTrgmTable(raw); herr == nil || ok {
		t.Fatalf("关闭的连接应如实返回 error（吞成 false 会静默跳过回填）：ok=%v err=%v", ok, herr)
	}
}

// TestSlimIndexTextNormBackfill 瘦身库重开时 finishTextNorm 会跑（meta 里没版本印记），
// 它以前对 events_trgm 发两条硬 SQL：瘦身库直接以 "清空 events_trgm: no such table" 打不开。
func TestSlimIndexTextNormBackfill(t *testing.T) {
	p := filepath.Join(t.TempDir(), "slim.db")
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("SlimIndex: %v", err)
	}
	// 抹掉回填印记 → 下次 Open 必走 finishTextNorm
	if _, err := db.W().Exec(`DELETE FROM meta WHERE key = 'text_norm_version'`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db2, err := Open(p)
	if err != nil {
		t.Fatalf("瘦身库重开（跑 text_norm 回填）不该失败: %v", err)
	}
	defer db2.Close()
	if has, err := db2.HasTrgm(); err != nil || has {
		t.Fatalf("回填不该把 events_trgm 弄回来: has=%v err=%v", has, err)
	}
}

// TestSlimTriggersMatchSchema 钉住 slimTriggers 与 schema.sql 的三条触发器：
// 去掉 events_trgm 的 INSERT 后必须逐句一致。手抄副本没别的约束，改 events_fts 的
// 写入形状（加列、加过滤）时漂了会静默拆开索引与 events。
func TestSlimTriggersMatchSchema(t *testing.T) {
	want := canonTriggers(t, regexp.MustCompile(`(?s)CREATE TRIGGER events_a[idu]\b.*?\bEND;`).FindAllString(schemaSQL, -1))
	got := canonTriggers(t, regexp.MustCompile(`(?s)CREATE TRIGGER events_a[idu]\b.*?\bEND;`).FindAllString(slimTriggers, -1))
	if n := len(regexp.MustCompile(`(?s)CREATE TRIGGER events_a[idu]\b.*?\bEND;`).FindAllString(slimTriggers, -1)); n != 3 {
		t.Fatalf("slimTriggers 应有 3 条触发器，实际 %d", n)
	}
	if got != want {
		t.Fatalf("slimTriggers 与 schema.sql 去 trgm 后的版本不一致（手抄副本漂了）\n--- slim\n%s\n--- schema - trgm\n%s", got, want)
	}
}

// canonTriggers 把触发器块规范化：去注释、去 events_trgm 语句、空白收成单空格。
func canonTriggers(t *testing.T, blocks []string) string {
	t.Helper()
	var out []string
	for _, blk := range blocks {
		var cur string
		var stmts []string
		for _, line := range strings.Split(blk, "\n") {
			t := strings.TrimSpace(line)
			if t == "" || strings.HasPrefix(t, "--") {
				continue
			}
			cur += " " + t
			if strings.HasSuffix(t, ";") {
				stmts = append(stmts, cur)
				cur = ""
			}
		}
		for _, st := range stmts {
			if strings.Contains(st, "events_trgm") {
				continue // 瘦身版就是把它拿掉
			}
			out = append(out, strings.Join(strings.Fields(st), " "))
		}
	}
	return strings.Join(out, "\n")
}

func count(t *testing.T, db *DB, table string) int {
	t.Helper()
	var n int
	if err := db.R().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}
