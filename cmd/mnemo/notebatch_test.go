package main

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// seedBatchNotes 造一批 pending 笔记：good（引文对得上）、bad（引文对不上）、nosrc（无来源会话）。
func seedBatchNotes(t *testing.T, dbPath string) (good, bad, nosrc int64) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var sid, quote string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT text FROM events WHERE session_id = ?1 AND length(text) > 20 LIMIT 1`, sid).Scan(&quote); err != nil {
		t.Fatal(err)
	}
	good, err = db.AddNote(store.Note{Kind: "decision", State: "pending", Text: "沙箱里构建必失败",
		SourceSession: sid, Quote: quote})
	if err != nil {
		t.Fatal(err)
	}
	bad, err = db.AddNote(store.Note{Kind: "decision", State: "pending", Text: "沙箱里可以直接跑构建",
		SourceSession: sid, Quote: "这条原话根本不存在于会话里"})
	if err != nil {
		t.Fatal(err)
	}
	nosrc, err = db.AddNote(store.Note{Kind: "decision", State: "pending", Text: "手写结论不需要引文"})
	if err != nil {
		t.Fatal(err)
	}
	return
}

// TestNoteAcceptBatchDryRunRollbackForce 批量 accept：dry-run 不写库；
// 有引文对不上的条目时整批回滚；--force 才能接受并记未核验；重复跑幂等。
func TestNoteAcceptBatchDryRunRollbackForce(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	good, bad, nosrc := seedBatchNotes(t, dbPath)
	stateOf := func(id int64) (string, int64) {
		db, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		n, err := db.NoteByID(id)
		if err != nil || n == nil {
			t.Fatalf("读笔记 #%d: %v", id, err)
		}
		return n.State, n.VerifiedAt
	}

	// dry-run（默认）：只打印预演，不写库
	out, err := runCLI(t, "note", "accept", "--batch", "--db", dbPath)
	if err != nil {
		t.Fatalf("batch dry-run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "dry-run") || !strings.Contains(out, "引文对不上来源会话") {
		t.Fatalf("dry-run 应预演出每条的判定：\n%s", out)
	}
	for _, id := range []int64{good, bad, nosrc} {
		if st, _ := stateOf(id); st != "pending" {
			t.Fatalf("dry-run 不该写库：#%d 状态变成 %s", id, st)
		}
	}

	// --apply：bad 引文对不上 → 整批回滚，全部仍 pending
	out, err = runCLI(t, "note", "accept", "--batch", "--apply", "--db", dbPath)
	if err == nil {
		t.Fatalf("有引文对不上的条目时批量应失败：\n%s", out)
	}
	if !strings.Contains(out, "已回滚") {
		t.Fatalf("失败要说明整批回滚：\n%s", out)
	}
	for _, id := range []int64{good, bad, nosrc} {
		if st, _ := stateOf(id); st != "pending" {
			t.Fatalf("回滚后 #%d 应仍 pending，得到 %s", id, st)
		}
	}

	// --force：全部接受，bad 记为未核验（verified_at=0）
	out, err = runCLI(t, "note", "accept", "--batch", "--apply", "--force", "--db", dbPath)
	if err != nil {
		t.Fatalf("batch apply --force: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已接受 3 条") {
		t.Fatalf("应接受 3 条：\n%s", out)
	}
	if st, v := stateOf(bad); st != "accepted" || v != 0 {
		t.Fatalf("--force 接受应 accepted 且未核验：state=%s verified=%d", st, v)
	}
	if st, v := stateOf(good); st != "accepted" || v == 0 {
		t.Fatalf("引文对得上的应 accepted 且写 verified_at：state=%s verified=%d", st, v)
	}

	// 幂等：再跑一次没有 pending，空操作成功
	out, err = runCLI(t, "note", "accept", "--batch", "--apply", "--db", dbPath)
	if err != nil {
		t.Fatalf("重复批量应幂等成功：%v\n%s", err, out)
	}
	if !strings.Contains(out, "没有 pending 笔记") {
		t.Fatalf("重复跑应提示没有 pending：\n%s", out)
	}
}

// TestNoteRejectBatchDryRunAndApply 批量 reject：dry-run 不写库，--apply 写；重复跑幂等。
func TestNoteRejectBatchDryRunAndApply(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	good, bad, nosrc := seedBatchNotes(t, dbPath)
	out, err := runCLI(t, "note", "reject", "--batch", "--db", dbPath)
	if err != nil {
		t.Fatalf("reject dry-run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "dry-run") {
		t.Fatalf("reject 批量默认应 dry-run：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, id := range []int64{good, bad, nosrc} {
		n, err := db.NoteByID(id)
		if err != nil || n == nil {
			t.Fatalf("dry-run 后查询 #%d 失败：%v", id, err)
		}
		if n.State != "pending" {
			t.Fatalf("dry-run 不该写库：#%d → %s", id, n.State)
		}
	}
	out, err = runCLI(t, "note", "reject", "--batch", "--apply", "--db", dbPath)
	if err != nil {
		t.Fatalf("reject apply: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已拒绝 3 条") {
		t.Fatalf("应拒绝 3 条：\n%s", out)
	}
	for _, id := range []int64{good, bad, nosrc} {
		n, err := db.NoteByID(id)
		if err != nil || n == nil {
			t.Fatalf("apply 后查询 #%d 失败：%v", id, err)
		}
		if n.State != "rejected" {
			t.Fatalf("#%d 应 rejected，得到 %s", id, n.State)
		}
	}
	out, err = runCLI(t, "note", "reject", "--batch", "--apply", "--db", dbPath)
	if err != nil || !strings.Contains(out, "没有 pending 笔记") {
		t.Fatalf("重复 reject 应幂等：%v\n%s", err, out)
	}
}

// TestNoteBatchLimitEnv MNEMO_BATCH_LIMIT 限制一次批量的条数。
func TestNoteBatchLimitEnv(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	seedBatchNotes(t, dbPath)
	t.Setenv("MNEMO_BATCH_LIMIT", "1")
	out, err := runCLI(t, "note", "reject", "--batch", "--apply", "--db", dbPath)
	if err != nil {
		t.Fatalf("batch limit: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已拒绝 1 条") {
		t.Fatalf("MNEMO_BATCH_LIMIT=1 应只处理 1 条：\n%s", out)
	}
}

// TestNoteBatchQuoteAndRecheckDryRun quote / recheck 的 --batch 入口也默认 dry-run，
// 并且受 MNEMO_BATCH_LIMIT 限制。
func TestNoteBatchQuoteAndRecheckDryRun(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	seedBatchNotes(t, dbPath)
	t.Setenv("MNEMO_BATCH_LIMIT", "5")
	if out, err := runCLI(t, "note", "quote", "--batch", "--db", dbPath); err != nil {
		t.Fatalf("quote --batch: %v\n%s", err, out)
	}
	out, err := runCLI(t, "note", "verify", "--recheck", "--batch", "--db", dbPath)
	if err != nil {
		t.Fatalf("verify recheck --batch dry-run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "dry-run") {
		t.Fatalf("recheck --batch 默认应 dry-run：\n%s", out)
	}
}

// TestNoteBatchLimitInvalidErrors 非法 MNEMO_BATCH_LIMIT 必须在**每个** --batch 入口直接报错，
// 不能吐 0 哨兵让 store 把 <=0 当默认上限（那样 verify 还会打「最近 0 条」与实际扫的 200 条不符）。
func TestNoteBatchLimitInvalidErrors(t *testing.T) {
	for _, bad := range []string{"abc", "0", "-3"} {
		for _, args := range [][]string{
			{"note", "accept", "--batch"},
			{"note", "reject", "--batch"},
			{"note", "quote", "--batch"},
			{"note", "verify", "--recheck", "--batch"},
		} {
			t.Run(bad+"/"+args[1], func(t *testing.T) {
				dbPath, _ := fixtureDB(t)
				seedBatchNotes(t, dbPath)
				t.Setenv("MNEMO_BATCH_LIMIT", bad)
				full := append(append([]string{}, args...), "--db", dbPath)
				out, err := runCLI(t, full...)
				if err == nil || !strings.Contains(err.Error(), "MNEMO_BATCH_LIMIT") {
					t.Fatalf("MNEMO_BATCH_LIMIT=%s 应直接报错并点出变量名：err=%v\n%s", bad, err, out)
				}
			})
		}
	}
}

// TestNoteBatchLimitExplicitFlagCapped 显式 --limit 不能绕过 --batch 的 MNEMO_BATCH_LIMIT 上限
// （flag 帮助承诺「批量模式受 MNEMO_BATCH_LIMIT 限制」）：超出直接报错，不静默夹小；
// 在上限内则正常生效。
func TestNoteBatchLimitExplicitFlagCapped(t *testing.T) {
	for _, cmdName := range []string{"quote", "verify"} {
		t.Run(cmdName, func(t *testing.T) {
			dbPath, _ := fixtureDB(t)
			seedBatchNotes(t, dbPath)
			t.Setenv("MNEMO_BATCH_LIMIT", "5")
			base := []string{"note", cmdName, "--batch", "--db", dbPath}
			if cmdName == "verify" {
				base = []string{"note", cmdName, "--recheck", "--batch", "--db", dbPath}
			}
			// 超出上限：报错并说清上限值
			out, err := runCLI(t, append(append([]string{}, base...), "--limit", "9")...)
			if err == nil || !strings.Contains(err.Error(), "MNEMO_BATCH_LIMIT=5") {
				t.Fatalf("%s --batch --limit 9 应报超上限：err=%v\n%s", cmdName, err, out)
			}
			// limit <= 0：报错
			if out, err := runCLI(t, append(append([]string{}, base...), "--limit", "0")...); err == nil || !strings.Contains(err.Error(), "--limit") {
				t.Fatalf("%s --batch --limit 0 应报错：err=%v\n%s", cmdName, err, out)
			}
			// 在上限内：正常跑完（verify --recheck --batch 仍 dry-run）
			out, err = runCLI(t, append(append([]string{}, base...), "--limit", "3")...)
			if err != nil {
				t.Fatalf("%s --batch --limit 3（<=5）应正常：%v\n%s", cmdName, err, out)
			}
		})
	}
}

// TestNoteBatchWithConcurrentWriter 批量写入与并发写（维护进程）共存：
// WAL + busy_timeout 下批量 accept 不应报错或丢条目。
func TestNoteBatchWithConcurrentWriter(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	good, bad, nosrc := seedBatchNotes(t, dbPath)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var addErrs []error
	wg.Add(1)
	go func() {
		defer wg.Done()
		// 模拟维护进程持续写库（新增笔记/更新）；错误要收集，不能丢弃（2026-12-29 审查）
		for i := 0; i < 20; i++ {
			if _, err := db.AddNote(store.Note{Kind: "decision", State: "pending", Text: "并发维护写入的笔记"}); err != nil {
				mu.Lock()
				addErrs = append(addErrs, err)
				mu.Unlock()
			}
		}
	}()
	out, err := runCLI(t, "note", "reject", "--batch", "--apply", "--db", dbPath)
	wg.Wait()
	if err != nil {
		db.Close()
		t.Fatalf("并发写入下批量应成功：%v\n%s", err, out)
	}
	if len(addErrs) > 0 {
		db.Close()
		t.Fatalf("并发维护写入不应报错（%d/20 失败）：%v", len(addErrs), addErrs[0])
	}
	// 断言真的把三条 seeded pending 拒了（不能只查子串「已拒绝」——“已拒绝 0 条”也包含它）
	if !strings.Contains(out, "已拒绝") || strings.Contains(out, "已拒绝 0 条") {
		t.Fatalf("应报出拒绝条数且非 0：\n%s", out)
	}
	for _, id := range []int64{good, bad, nosrc} {
		n, nerr := db.NoteByID(id)
		if nerr != nil || n == nil {
			db.Close()
			t.Fatalf("查询 #%d 失败：%v", id, nerr)
		}
		if n.State != "rejected" {
			db.Close()
			t.Fatalf("并发写下列表中的 #%d 也应被拒绝（不丢条目），得到 %s", id, n.State)
		}
	}
	db.Close()
}

// TestLimitFlagRejectedAcrossCmds 同类扫到的其它 --limit 静默夹值点：
// note quote / note review --accepted / sessions ls / sessions show 的 --limit < 1 都直接报错，
// 不再静默换成默认值（那样输出条数与用户给的 flag 对不上）。
func TestLimitFlagRejectedAcrossCmds(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	seedBatchNotes(t, dbPath)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	cases := [][]string{
		{"note", "quote"},
		{"note", "review", "--accepted", "--older-than", "90d", "--dry"},
		{"sessions", "ls"},
		{"sessions", "show", sid},
	}
	for _, base := range cases {
		t.Run(strings.Join(base, " "), func(t *testing.T) {
			full := append(append([]string{}, base...), "--limit", "0", "--db", dbPath)
			out, err := runCLI(t, full...)
			if err == nil || !strings.Contains(err.Error(), "--limit") {
				t.Fatalf("%s --limit 0 应报错并点出 flag：err=%v\n%s", strings.Join(base, " "), err, out)
			}
			// 合法值照常工作
			ok := append(append([]string{}, base...), "--limit", "5", "--db", dbPath)
			if out, err := runCLI(t, ok...); err != nil {
				t.Fatalf("%s --limit 5 应正常：%v\n%s", strings.Join(base, " "), err, out)
			}
		})
	}

	// note quote --min 越界同样报错（不再静默换成 0.7，否则输出的「下限」与实际不符）
	for _, bad := range []string{"0", "-0.5", "1.5"} {
		out, err := runCLI(t, "note", "quote", "--min", bad, "--db", dbPath)
		if err == nil || !strings.Contains(err.Error(), "--min") {
			t.Fatalf("note quote --min %s 应报错：err=%v\n%s", bad, err, out)
		}
	}
}

// TestNoteQuoteJSONAppliesMin `--json` 也必须吃 `--min`：覆盖率低于下限的引文一条都不许出
// （以前 --json 分支没筛，--min 0.95 照样吐覆盖率 0.02 的引文）。顺带钉住「空结果是 [] 不是 null」。
func TestNoteQuoteJSONAppliesMin(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp/pi"}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	sid := "01a00000-dddd-7000-8000-000000000004"
	if err := db.UpsertSession(store.SessionRow{ID: sid, SourceID: "pi", Harness: "pi", Project: "/p", StartedAt: 1}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: sid, TurnIdx: 1, TS: 1, Role: "assistant", Kind: "turn", Text: "决定：构建一律走 tools/sandbox.sh，别直跑宿主"},
	}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{Project: "p", Kind: "decision", State: "pending", SourceSession: sid,
		Text: "构建一律走 tools/sandbox.sh，另外还要补两段跟这句话完全无关的说明文字用来稀释覆盖率，再加一串与事件没有任何重合的字眼比如调度器和面板"}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	// 低限：--json 应给出候选，且覆盖率都 >= 下限
	out, err := runCLI(t, "note", "quote", "--json", "--min", "0.05", "--db", dbPath)
	if err != nil {
		t.Fatalf("note quote --json --min 0.05: %v\n%s", err, out)
	}
	var sugs []store.QuoteSuggestion
	if err := json.Unmarshal([]byte(out), &sugs); err != nil {
		t.Fatalf("--json 输出不是合法 JSON 数组：%v\n%s", err, out)
	}
	if len(sugs) == 0 {
		t.Fatalf("--min 0.05 应至少给一条候选：%s", out)
	}
	for _, s := range sugs {
		if s.Coverage < 0.05 {
			t.Fatalf("--min 0.05 吐出覆盖率 %.2f 的引文：%+v", s.Coverage, s)
		}
	}
	// 高限（0.99）：--json 必须给空数组 []（不是 null，也不是全部候选），人类可读分支口径相同
	high, err := runCLI(t, "note", "quote", "--json", "--min", "0.99", "--db", dbPath)
	if err != nil {
		t.Fatalf("note quote --json --min 0.99: %v\n%s", err, high)
	}
	if got := strings.TrimSpace(high); got != "[]" {
		t.Fatalf("--min 0.99 下 --json 应输出 []（不只是空），得到 %q", got)
	}
	human, err := runCLI(t, "note", "quote", "--min", "0.99", "--db", dbPath)
	if err != nil {
		t.Fatalf("note quote --min 0.99: %v\n%s", err, human)
	}
	if strings.Contains(human, "sandbox.sh") {
		t.Fatalf("--min 0.99 下人类可读分支也不该列出低覆盖率引文：\n%s", human)
	}
}

// TestNoteQuoteShowNegativeRejected `--show` 负值不能被静默当成 0（全列）：0 是合法的「全列」，
// 负值说明 flag 用错了，必须报错而不是改口径。
func TestNoteQuoteShowNegativeRejected(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "note", "quote", "--show", "-1", "--db", dbPath)
	if err == nil || !strings.Contains(err.Error(), "--show") {
		t.Fatalf("note quote --show -1 应报错并点出 flag：err=%v\n%s", err, out)
	}
	// 合法边界：0 = 全列、正值照常
	for _, ok := range []string{"0", "5"} {
		if out, err := runCLI(t, "note", "quote", "--show", ok, "--db", dbPath); err != nil {
			t.Fatalf("note quote --show %s 应正常：%v\n%s", ok, err, out)
		}
	}
}

// TestNoteQuoteJSONApplyRejected `--json` 与 `--apply` 同用不能被静默当成干跑（写库请求不能消失）。
func TestNoteQuoteJSONApplyRejected(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "note", "quote", "--json", "--apply", "--db", dbPath)
	if err == nil || !strings.Contains(err.Error(), "--json") || !strings.Contains(err.Error(), "--apply") {
		t.Fatalf("note quote --json --apply 应报错并点出两个 flag：err=%v\n%s", err, out)
	}
	// 单独用各自照常
	if out, err := runCLI(t, "note", "quote", "--json", "--db", dbPath); err != nil {
		t.Fatalf("note quote --json 应正常：%v\n%s", err, out)
	}
	if out, err := runCLI(t, "note", "quote", "--apply", "--db", dbPath); err != nil {
		t.Fatalf("note quote --apply 应正常：%v\n%s", err, out)
	}
}

// TestNoteQuoteJSONRespectsShow `--show` 在 --json 路径同样生效（以前 JSON 分支提前返回，flag 被静默忽略）。
func TestNoteQuoteJSONRespectsShow(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp/pi"}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	sid := "01a00000-eeee-7000-8000-000000000005"
	if err := db.UpsertSession(store.SessionRow{ID: sid, SourceID: "pi", Harness: "pi", Project: "/p", StartedAt: 1}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: sid, TurnIdx: 1, TS: 1, Role: "assistant", Kind: "turn", Text: "决定：构建一律走 tools/sandbox.sh，别直跑宿主"},
	}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	for _, txt := range []string{"构建一律走 tools/sandbox.sh，别直跑宿主", "别直跑宿主，构建一律走 tools/sandbox.sh"} {
		if _, err := db.AddNote(store.Note{Project: "p", Kind: "decision", State: "pending", SourceSession: sid, Text: txt}); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	db.Close()

	decode := func(args ...string) []store.QuoteSuggestion {
		t.Helper()
		out, err := runCLI(t, append([]string{"note", "quote", "--json", "--db", dbPath}, args...)...)
		if err != nil {
			t.Fatalf("note quote --json %v: %v\n%s", args, err, out)
		}
		var sugs []store.QuoteSuggestion
		if err := json.Unmarshal([]byte(out), &sugs); err != nil {
			t.Fatalf("输出不是 JSON 数组：%v\n%s", err, out)
		}
		return sugs
	}
	all := decode("--min", "0.05")
	if len(all) < 2 {
		t.Fatalf("应至少 2 条候选：%d\n%+v", len(all), all)
	}
	if one := decode("--min", "0.05", "--show", "1"); len(one) != 1 {
		t.Fatalf("--show 1 在 --json 路径应只给 1 条，得到 %d", len(one))
	}
	if all0 := decode("--min", "0.05", "--show", "0"); len(all0) != len(all) {
		t.Fatalf("--show 0 应全列：%d vs %d", len(all0), len(all))
	}
}
