package store

import (
	"strings"
	"testing"
)

// TestIngestRedactsCredentials 入库即打码：会话里贴的 key 不该原样落进 events / FTS / blob。
//
// 这条守的是泄露面而不是"功能"：mnemo 采的是完整会话记录，而会话里天然有 key
// （`export XX=sk-…`、curl 的 Authorization、贴一段 .env）。原样入库之后它会顺着
// ① 注入给另一个 harness ② mnemo sync ③ 备份/分享 .db 三条路扩散出去。
func TestIngestRedactsCredentials(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	// 运行时拼出来：文件里不留"长得像真 key"的字面量，否则 doc 层索引会把测试数据收进库
	secret := "sk-proj-" + strings.Repeat("abcdefgh", 2) + "wx"
	text := "部署前先 export OPENAI_API_KEY=" + secret + " 然后跑脚本"

	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 1, TS: 1,
		Role: "user", Kind: "turn", Text: text}}); err != nil {
		t.Fatal(err)
	}

	// v4 起 bigram 只活在 events_cjk 索引里（events 不再有这一列）——
	// 所以"派生列有没有漏明文"要分两处验：text_norm 在表上，bigram 在索引里。
	var got, norm string
	if err := db.R().QueryRow(`SELECT text, text_norm FROM events WHERE session_id='s1'`).
		Scan(&got, &norm); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{got, norm} {
		if strings.Contains(col, secret) {
			t.Fatalf("明文 key 进了库：%q", col)
		}
	}
	// 打码要保留辨认线索和环境上下文，否则这段记忆就废了
	if !strings.Contains(got, "部署前先 export OPENAI_API_KEY=") || !strings.Contains(got, "然后跑脚本") {
		t.Fatalf("打码不该吃掉上下文：%q", got)
	}

	// FTS / trigram 也必须干净（external content 索引查的是派生列）
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_fts WHERE events_fts MATCH '"abcdefghijklmnopqrstuvwx"'`).Scan(&n); err != nil {
		t.Fatalf("查 events_fts: %v", err)
	}
	if n != 0 {
		t.Fatalf("FTS 里还能查到明文 → %d 条", n)
	}
	// 子串索引是 detail=column（不支持短语查询）→ 用与线上同一条路：三元组 AND + instr 校验
	if got := trgmContains(t, db, "abcdefghijklmnopqrstuvwx"); got != 0 {
		t.Fatalf("子串索引里还能查到明文 → %d 条", got)
	}
	// 上下文仍然可检索（打码不是把这段记忆删掉）
	var hits int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_fts WHERE events_fts MATCH '部署前先'`).Scan(&hits); err != nil {
		t.Fatal(err)
	}
	if hits == 0 {
		t.Fatal("打码后上下文应仍可检索")
	}

	// 关掉打码（MNEMO_REDACT=0）时原样保存 —— 那是用户的选择，但要真生效
	t.Setenv("MNEMO_REDACT", "0")
	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 2, TS: 2,
		Role: "user", Kind: "turn", Text: "老配置 " + secret}}); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT text FROM events WHERE session_id='s1' AND turn_idx=2`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, secret) {
		t.Fatalf("MNEMO_REDACT=0 时应原样保存：%q", got)
	}
}

// TestRedactScanAndApply 存量清理：打码上线之前的老文本要能被扫出来并真的改写，
// 且改完 FTS 与表一致（明文查不到、上下文还查得到）。
func TestRedactScanAndApply(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	secret := "ghp_" + strings.Repeat("abcdefgh", 3) + "01"
	// 直接写库 = 模拟"打码上线之前就躺着的老事件"
	if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES ('s1',1,1,'user','turn',?1,?2,'h-legacy')`,
		"token "+secret+" 别外传", "token "+secret+" 别外传"); err != nil {
		t.Fatal(err)
	}

	// 1) 只扫不改
	rep, err := db.RedactScan(false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Hits == 0 || rep.Tables["events"].Hit != 1 {
		t.Fatalf("应扫到 1 行明文：%+v", rep)
	}
	if rep.ByPattern["github"] == 0 {
		t.Fatalf("应归类到 github：%+v", rep.ByPattern)
	}
	var txt string
	if err := db.R().QueryRow(`SELECT text FROM events WHERE hash='h-legacy'`).Scan(&txt); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(txt, secret) {
		t.Fatal("不带 --apply 时不该改库")
	}

	// 2) 真改
	rep2, err := db.RedactScan(true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Tables["events"].Rows != 1 {
		t.Fatalf("应改写 1 行：%+v", rep2.Tables["events"])
	}
	if err := db.R().QueryRow(`SELECT text FROM events WHERE hash='h-legacy'`).Scan(&txt); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(txt, secret) {
		t.Fatalf("没打掉：%q", txt)
	}
	// 3) FTS 与 trigram 跟着一致：明文查不到、上下文查得到
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_fts WHERE events_fts MATCH '` + secret + `'`).Scan(&n); err != nil {
		t.Fatalf("查 events_fts: %v", err)
	}
	if n != 0 {
		t.Fatalf("FTS 里还有明文 → %d", n)
	}
	if got := trgmContains(t, db, secret); got != 0 {
		t.Fatalf("子串索引里还有明文 → %d", got)
	}
	var hits int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_fts WHERE events_fts MATCH '别外传'`).Scan(&hits); err != nil {
		t.Fatal(err)
	}
	if hits == 0 {
		t.Fatal("改完上下文应仍可检索（记住：UPDATE 触发器缺了就会这样静默丢词）")
	}

	// 4) 幂等：再扫一遍零命中
	rep3, err := db.RedactScan(true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep3.Hits != 0 {
		t.Fatalf("第二次不该再命中：%+v", rep3)
	}
}

// TestRedactScanEventsAfter 增量扫描（维护里的只读步骤）：游标前进、命中数累加。
func TestRedactScanEventsAfter(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	// 一条干净、一条含明文（直接写库，绕过入库打码）
	if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES ('s1',1,1,'user','turn','干净的一条','干净的一条','h1'),
		       ('s1',2,2,'user','turn',?1,?1,'h2')`, "AKIA"+strings.Repeat("Q", 16)); err != nil {
		t.Fatal(err)
	}
	scanned, hits, maxID, byPattern, err := db.RedactScanEventsAfter(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if scanned != 2 || hits != 1 || maxID == 0 || byPattern["aws"] != 1 {
		t.Fatalf("增量扫描结果不对：scanned=%d hits=%d maxID=%d by=%v", scanned, hits, maxID, byPattern)
	}
	if err := db.MarkRedactScanned(maxID, hits); err != nil {
		t.Fatal(err)
	}
	upto, total, at, err := db.RedactProgress()
	if err != nil || upto != maxID || total != hits || at == 0 {
		t.Fatalf("进度没写进去：upto=%d total=%d at=%d err=%v", upto, total, at, err)
	}
}

// TestIngestDedupeIgnoresRedaction 去重键（events.hash）必须与"是否打码"无关。
//
// 为什么这条是硬约束：老库里的事件 hash 是按**明文**算的。如果升级后用打码文本算 hash，
// 那么重读同一行（游标重置、会话文件末尾追加导致整文件重读）就会把旧事件当成新事件
// 再存一遍 —— 库会随升级慢慢膨胀，而且召回里出现重复片段。
func TestIngestDedupeIgnoresRedaction(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	text := "先 export KEY=" + "sk-proj-" + strings.Repeat("abcdefgh", 2) + "wx" + " 再跑"

	n1, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "user", Kind: "turn", Text: text}})
	if err != nil || n1 != 1 {
		t.Fatalf("首次应写入 1 条：n=%d err=%v", n1, err)
	}
	// 关掉打码再插同一条（模拟老库的明文 hash 与新的打码 hash 对撞）
	t.Setenv("MNEMO_REDACT", "0")
	n2, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 2, TS: 2, Role: "user", Kind: "turn", Text: text}})
	if err != nil {
		t.Fatal(err)
	}
	if n2 != 0 {
		t.Fatalf("同一段文本在打码/不打码下应算出同一个 hash（去重），实际又写了 %d 条", n2)
	}
}
