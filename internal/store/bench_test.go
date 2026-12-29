package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// TestBenchResultsPersistRerank v23：重排口径（在/不在 + 降级次数）随成绩行落库并能读回。
//
// 为什么要有这两列（纪律③）：重排是纯重排器（只动 @1 不动 @8），而它开没开、服务忙时
// 整批降级了几次，以前只有环境变量里有 —— 事后看库只能猜。2026-12-01 实测 paraphrase
// 从 23/25/27 掉到 20/24/27 就是降级，不是算法变差。
func TestBenchResultsPersistRerank(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	err = db.SaveBenchResults("/tmp/needles-950.jsonl", "pro", "", []BenchResult{
		{Kind: "合计", N: 10, Hit1: 5, Hit3: 8, Hit8: 9},
	}, 100, BenchProvenance{Version: "v9", Commit: "abc", Rerank: "on-local", RerankDegraded: 3})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("应有 1 行：%+v", rows)
	}
	if rows[0].Rerank != "on-local" || rows[0].RerankDegraded != 3 {
		t.Fatalf("重排口径没读回：state=%q degraded=%d", rows[0].Rerank, rows[0].RerankDegraded)
	}

	// 旧行（没记过重排）保持空串，不能倒推成 off
	if err := db.SaveBenchResults("/tmp/notes-20.jsonl", "base", "", []BenchResult{
		{Kind: "合计", N: 20, Hit1: 8, Hit3: 10, Hit8: 10},
	}, 100, BenchProvenance{Version: "v9", Commit: "abc"}); err != nil {
		t.Fatal(err)
	}
	rows, err = db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if filepath.Base(r.Set) == "notes-20.jsonl" && r.Rerank != "" {
			t.Fatalf("没记过重排的行应为空串（不可归因），拿到 %q", r.Rerank)
		}
	}
}

// TestLatestBenchResultsToleratesOldSchema 读路径要能打开比代码旧的快照。
//
// 2026-12-08 实测：`bench baseline --promote <上周快照>` 直接报
// `SQL logic error: no such column: rerank_state` —— promote 是快照→活库的唯一通道，
// 而 OpenRead 不跑 ensureSchema（v23 之前建的快照全是 v22）。缺列按"还没记过"处理。
func TestLatestBenchResultsToleratesOldSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	// v22 的 bench_results 列集（没有 rerank_state / rerank_degraded）
	stmts := []string{
		`CREATE TABLE bench_results (
			id INTEGER PRIMARY KEY, set_path TEXT NOT NULL, kind TEXT NOT NULL, n INTEGER NOT NULL,
			hit1 INTEGER NOT NULL, hit3 INTEGER NOT NULL, hit8 INTEGER NOT NULL, mrr REAL NOT NULL,
			fp INTEGER NOT NULL, p50_ms INTEGER NOT NULL, p95_ms INTEGER NOT NULL,
			tier TEXT NOT NULL DEFAULT 'base', mode TEXT, sessions_at INTEGER NOT NULL,
			created_at INTEGER NOT NULL, r8 REAL, project TEXT NOT NULL DEFAULT '',
			mnemo_version TEXT NOT NULL DEFAULT '', build_commit TEXT NOT NULL DEFAULT '',
			bin_path TEXT NOT NULL DEFAULT '', db_snapshot TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO bench_results
			(set_path, kind, n, hit1, hit3, hit8, mrr, fp, p50_ms, p95_ms, tier, mode, sessions_at, created_at,
			 r8, project, mnemo_version, build_commit, bin_path, db_snapshot)
			VALUES ('/x/needles-950.jsonl','合计',10,5,8,9,0.7,0,1,2,'pro','',100,1700000000000,0.5,'mnemo','v9','abc','/bin/mnemo','/snap.db')`,
	}
	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()

	db, err := OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatalf("旧 schema 不该让读路径报错：%v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("应有 1 行：%+v", rows)
	}
	r := rows[0]
	if r.Rerank != "" || r.RerankDegraded != 0 {
		t.Fatalf("缺列应读成空串/0（不可归因），拿到 state=%q degraded=%d", r.Rerank, r.RerankDegraded)
	}
	if r.Version != "v9" || r.Snapshot != "/snap.db" {
		t.Fatalf("已有列照常读：%+v", r)
	}
}

// TestBenchRerankBaseTierNormalized base 档恒 off：读路径归一 + **留痕**，写路径不改写。
//
// 为什么要有它（2026-12-08 审查）：a7b3ee4 的落库只看 MNEMO_RERANK_URL，把 base 行写成
// on-local；而"更早的备份 / 另一端的库"被 promote 时会把错口径带回活库。修正路径放在读路径，
// 但**必须留痕**：原值进 RerankRaw（--json 可见），否则备份库/文档/工具三方对不上时没人说得清。
// 写路径反过来不许偷偷改调用方的 provenance —— 盘上就该是"当时测到什么"。
func TestBenchRerankBaseTierNormalized(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// ① 写路径：原样落库（on-local/7 不被悄悄改掉）
	if err := db.SaveBenchResults("/x/n.jsonl", "base", "", []BenchResult{
		{Kind: "合计", N: 1, Hit1: 1},
	}, 1, BenchProvenance{Version: "v9", Commit: "abc", Rerank: "on-local", RerankDegraded: 7}); err != nil {
		t.Fatal(err)
	}
	var storedState string
	var storedDegraded int
	if err := db.R().QueryRow(`SELECT rerank_state, rerank_degraded FROM bench_results`).Scan(&storedState, &storedDegraded); err != nil {
		t.Fatal(err)
	}
	if storedState != "on-local" || storedDegraded != 7 {
		t.Fatalf("写路径不该改写调用方给的 provenance，盘上是 %q/%d", storedState, storedDegraded)
	}
	// 读路径：按档位归一，但原值留在 RerankRaw
	got := mustOnlyRow(t, db)
	if got.Rerank != "off" || got.RerankDegraded != 0 {
		t.Fatalf("base 行读出来应是 off/0，拿到 %q/%d", got.Rerank, got.RerankDegraded)
	}
	if got.RerankRaw != "on-local" {
		t.Fatalf("归一必须留痕（原值 on-local），拿到 %q", got.RerankRaw)
	}

	// ② 盘上写错（模拟另一端的旧库）同样归一 + 留痕
	if _, err := db.W().Exec(`UPDATE bench_results SET rerank_state='on-remote', rerank_degraded=4 WHERE tier='base'`); err != nil {
		t.Fatal(err)
	}
	got = mustOnlyRow(t, db)
	if got.Rerank != "off" || got.RerankRaw != "on-remote" || got.RerankDegraded != 0 {
		t.Fatalf("盘上 on-remote 应归一成 off 并留原值，拿到 %q/%q/%d", got.Rerank, got.RerankRaw, got.RerankDegraded)
	}

	// ③ 空串（v23 之前没记过）保持空串：不伪造历史，也不算"归一过"
	if _, err := db.W().Exec(`UPDATE bench_results SET rerank_state='' WHERE tier='base'`); err != nil {
		t.Fatal(err)
	}
	got = mustOnlyRow(t, db)
	if got.Rerank != "" || got.RerankRaw != "" {
		t.Fatalf("没记过的行不该被伪造，拿到 %q/%q", got.Rerank, got.RerankRaw)
	}

	// ④ pro 档不受影响（on-local 是它的正常口径）
	if err := db.SaveBenchResults("/x/n.jsonl", "pro", "", []BenchResult{
		{Kind: "合计", N: 1, Hit1: 1},
	}, 1, BenchProvenance{Version: "v9", Commit: "abc", Rerank: "on-local"}); err != nil {
		t.Fatal(err)
	}
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Tier == "pro" && (r.Rerank != "on-local" || r.RerankRaw != "") {
			t.Fatalf("pro 档不该被归一：%+v", r)
		}
	}
}

func mustOnlyRow(t *testing.T, db *DB) BenchResult {
	t.Helper()
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("应有 1 行：%+v", rows)
	}
	return rows[0]
}

// TestBenchRerankDegradedRawKept 归一成 off 时也要保留原降级条数。
//
// 2026-12-08 审查：promote 用归一后的值搬库，把"盘上 on-local/9"变成"off/0"，
// 连"这组数当时降级了 9 次"的证据一起抹掉。原值必须两边都留（state + degraded）。
func TestBenchRerankDegradedRawKept(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveBenchResults("/x/n.jsonl", "base", "", []BenchResult{
		{Kind: "合计", N: 1, Hit1: 1},
	}, 1, BenchProvenance{Version: "v9", Commit: "abc", Rerank: "on-local", RerankDegraded: 9}); err != nil {
		t.Fatal(err)
	}
	r := mustOnlyRow(t, db)
	if r.Rerank != "off" || r.RerankDegraded != 0 {
		t.Fatalf("视图值应是 off/0：%+v", r)
	}
	if r.RerankRaw != "on-local" || r.RerankDegradedRaw != 9 {
		t.Fatalf("原始值要完整保留（on-local/9），拿到 %q/%d", r.RerankRaw, r.RerankDegradedRaw)
	}
}

// TestSaveBenchResultsEmbedModelGating 守 embed_model 的两条不变量：
//  1. base 档不调模型 → 就算库里配了 embed_model 也必须写空串（不能伪造归因）；
//  2. 搬运行（CreatedAt>0）的空 embed_model 必须保持空（不可归因），不得回落当前配置；
//  3. 对照组：pro 档新测量行回落当前配置，行自带非空值原样保留。
//
// 改坏这两条会静默伪造归因（2026-12-29 审查）。
func TestSaveBenchResultsEmbedModelGating(t *testing.T) {
	// 本机可能设了 MNEMO_EMBED_MODEL：测试要验证「env 为空才回落库内 meta」口径，先隔离。
	t.Setenv("MNEMO_EMBED_MODEL", "")
	// 能力总开关也要隔离：MNEMO_CAP_VECTOR_EMBED=0 时 tier.Allows 判 pro 档不可用，
	// 回落路径根本不会走，pro 新行会拿到空串（消融环境下用例假失败）。
	t.Setenv("MNEMO_CAP_VECTOR_EMBED", "1")
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("embed_model", "m1"); err != nil {
		t.Fatal(err)
	}
	row := []BenchResult{{Kind: "合计", N: 1, Hit1: 1}}
	prov := BenchProvenance{Version: "v9"}

	if err := db.SaveBenchResults("/x/base.jsonl", "base", "", row, 1, prov); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("/x/pro-new.jsonl", "pro", "", row, 1, prov); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("/x/pro-carried.jsonl", "pro", "", []BenchResult{
		{Kind: "合计", N: 1, Hit1: 1, CreatedAt: 1700000000000},
	}, 1, prov); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("/x/pro-given.jsonl", "pro", "", []BenchResult{
		{Kind: "合计", N: 1, Hit1: 1, EmbedModel: "snap-model"},
	}, 1, prov); err != nil {
		t.Fatal(err)
	}

	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	bySet := map[string]BenchResult{}
	for _, r := range rows {
		bySet[r.Set] = r
	}
	if got := bySet["/x/base.jsonl"].EmbedModel; got != "" {
		t.Fatalf("base 档不调模型，embed_model 必须写空串，拿到 %q", got)
	}
	if got := bySet["/x/pro-carried.jsonl"].EmbedModel; got != "" {
		t.Fatalf("搬运行的空 embed_model 必须保持空（不可归因），拿到 %q", got)
	}
	if got := bySet["/x/pro-new.jsonl"].EmbedModel; got != "m1" {
		t.Fatalf("pro 档新测量应回落当前配置 m1，拿到 %q", got)
	}
	if got := bySet["/x/pro-given.jsonl"].EmbedModel; got != "snap-model" {
		t.Fatalf("行自带 embed_model 应原样保留，拿到 %q", got)
	}
}

// TestArchiveCandidatesRejectsInvalidArgs 非法 days/keep 不再静默改写成默认值：
// store 直接报错，避免调用方输出打印的原值与实际生效值不一致。
func TestArchiveCandidatesRejectsInvalidArgs(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.AddNote(Note{Kind: "decision", State: "rejected", Text: "老结论"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE notes SET updated_at = 1`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		days, keep int
		want       string
	}{
		{0, 0, "days 必须 >= 1"},
		{-5, 0, "days 必须 >= 1"},
		{30, -1, "keep 必须 >= 0"},
	} {
		_, err := db.ArchiveCandidates(tc.days, tc.keep)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("days=%d keep=%d 应报 %q，拿到 %v", tc.days, tc.keep, tc.want, err)
		}
	}
	// 边界合法值：days=1/keep=0 正常工作。
	cands, err := db.ArchiveCandidates(1, 0)
	if err != nil {
		t.Fatalf("合法参数不该报错：%v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("应有 1 条候选，拿到 %d", len(cands))
	}
}

// TestRestoreNoteReadOnlyGuard 只读句柄上调 RestoreNote 必须报 ErrReadOnly 而不是 nil 解引用 panic：
// 同包写方法一律先判 d.w == nil（OpenRead 打开的句柄 w 恒为 nil）。
func TestRestoreNoteReadOnlyGuard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mnemo.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	db, err := OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.RestoreNote(Note{Kind: "decision", State: "rejected", Text: "x"}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("只读句柄上 RestoreNote 应报 ErrReadOnly，拿到 %v", err)
	}
}

// TestRestoreNoteDanglingSuperseded 悬空 superseded_by（目标不在主表）不能把整条笔记
// 撞在外键上恢复不了：清成 NULL 照样写回；目标存在时原样保留。
func TestRestoreNoteDanglingSuperseded(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, err := db.RestoreNote(Note{Kind: "decision", State: "superseded", Text: "悬空", SupersededBy: 999})
	if err != nil {
		t.Fatalf("悬空 superseded_by 应清空后写回，拿到 %v", err)
	}
	n, err := db.NoteByID(got)
	if err != nil || n == nil {
		t.Fatalf("恢复后的笔记读不回：%v", err)
	}
	if n.SupersededBy != 0 {
		t.Fatalf("悬空 superseded_by 应写成 NULL(0)，拿到 %d", n.SupersededBy)
	}
	// 目标真存在时保留引用
	got2, err := db.RestoreNote(Note{Kind: "decision", State: "superseded", Text: "有效引用", SupersededBy: got})
	if err != nil {
		t.Fatal(err)
	}
	n2, err := db.NoteByID(got2)
	if err != nil || n2 == nil {
		t.Fatal(err)
	}
	if n2.SupersededBy != got {
		t.Fatalf("有效 superseded_by 应保留 %d，拿到 %d", got, n2.SupersededBy)
	}
}

// TestRestoreNoteIDOccupied 原 id 已被占用时不覆盖现有笔记，分配新 id；id 空着时沿用原 id。
func TestRestoreNoteIDOccupied(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	first, err := db.RestoreNote(Note{ID: 7, Kind: "decision", State: "rejected", Text: "占位"})
	if err != nil || first != 7 {
		t.Fatalf("id 空着应沿用原 id 7，拿到 %d %v", first, err)
	}
	got, err := db.RestoreNote(Note{ID: 7, Kind: "decision", State: "rejected", Text: "后来者"})
	if err != nil {
		t.Fatalf("id 冲突应分配新 id 而不是报错：%v", err)
	}
	if got == 7 {
		t.Fatal("id 冲突时不能复用 7（会盖掉现有笔记）")
	}
	n, err := db.NoteByID(7)
	if err != nil || n == nil || n.Text != "占位" {
		t.Fatalf("现有笔记不能被覆盖：%+v %v", n, err)
	}
	// 写连接已关：非 id 冲突的错误原样返回（不重试、不 panic）
	db.Close()
	if _, err := db.RestoreNote(Note{ID: 8, Kind: "decision", State: "rejected", Text: "x"}); err == nil {
		t.Fatal("写连接已关应返回错误")
	}
}
