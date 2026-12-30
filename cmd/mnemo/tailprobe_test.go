package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 实验探针（默认跳过）：量"尾部精确串通道"值不值得做。
//
//	MNEMO_TAIL_PROBE=1 go test ./cmd/mnemo -run TestTailProbe -v
//
// 三个数决定去留：① 全量解压 34k blobs 要多久（预算 80 ms，超了就别谈线上）；
// ② 尾巴里有多少"只在尾巴出现"的独特串（可救量的上限）；③ 这些串能不能被现链路找到。
func TestTailProbe(t *testing.T) {
	if os.Getenv("MNEMO_TAIL_PROBE") == "" {
		t.Skip("探针：设 MNEMO_TAIL_PROBE=1 才跑")
	}
	dbPath := os.Getenv("MNEMO_PROBE_DB")
	if dbPath == "" {
		dbPath = defaultDB()
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	fmt.Printf("db=%s InlineMax=%d\n", dbPath, store.InlineMax)
	ids, err := truncatedIDs(db, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("可解压的截断事件：%d 条\n", len(ids))

	// ① 全量解压一遍要多久（线上每次查询都要付这个钱）
	t0 := time.Now()
	var bytes int64
	texts := make([]string, 0, len(ids))
	for _, id := range ids {
		full, err := db.BlobText(id)
		if err != nil {
			continue
		}
		bytes += int64(len(full))
		texts = append(texts, full)
	}
	pass := time.Since(t0)
	fmt.Printf("① 全量解压 %d 条 / %.0f MB → %v（每轮查询都要付）\n", len(texts), float64(bytes)/1e6, pass)

	// ② 尾巴独有、且看起来独特的串：只统计"在尾巴里、不在内联前 2048 字节里"的长 token
	var tailOnly, sampled int
	seen := map[string]bool{}
	for i, id := range ids {
		if i >= 400 {
			break
		}
		full, err := db.BlobText(id)
		if err != nil {
			continue
		}
		if len(full) <= store.InlineMax {
			continue
		}
		inline, tail := full[:store.InlineMax], full[store.InlineMax:]
		sampled++
		for _, tok := range distinctiveTokens(tail) {
			if seen[tok] || strings.Contains(inline, tok) {
				continue
			}
			seen[tok] = true
			tailOnly++
		}
	}
	fmt.Printf("② 抽 %d 条截断事件：尾巴独有 distinctive 串 %d 个（平均 %.1f 个/条）\n",
		sampled, tailOnly, div(tailOnly, sampled))

	// ③ 这些串现在能不能被 FTS 找到（取前 20 个试）
	var found, tried int
	for tok := range seen {
		if tried >= 20 {
			break
		}
		tried++
		if queryInt(t, db, `SELECT COUNT(*) FROM events_fts WHERE events_fts MATCH ?1`, `"`+tok+`"`) > 0 {
			found++
		}
	}
	fmt.Printf("③ 抽 %d 个尾巴独有串查 events_fts：%d 个命中（真盲的才是可救量）\n", tried, found)

	// ④ 造一套"只存在于尾巴里"的题集，量现链路能救几个（预期 0 = 这条通道现在完全没有）
	var lines []string
	for _, cand := range tailCandidates(t, db, 400) {
		if len(lines) >= 30 {
			break
		}
		if queryInt(t, db, `SELECT COUNT(*) FROM events_fts WHERE events_fts MATCH ?1`, `"`+cand.tok+`"`) > 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf(`{"q":%q,"kind":"taily","expect_session":%q}`, cand.tok, cand.sid))
	}
	out := "/tmp/tail-only-set.jsonl"
	if err := os.WriteFile(out, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("④ 造了 %d 条只有尾巴才有答案的题 → %s（下一步：mnemo bench eval --set 它 --allow-live）\n", len(lines), out)
}

func div(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

// truncatedIDs 正文贴住 inline 上限、且有外置正文的事件 id。
func truncatedIDs(db *store.DB, limit int) ([]int64, error) {
	q := `SELECT e.id FROM events e
		WHERE LENGTH(CAST(e.text AS BLOB)) >= ?1
		  AND EXISTS (SELECT 1 FROM event_blobs b WHERE b.event_id = e.id)
		ORDER BY e.id`
	args := []any{store.InlineMax - 8}
	if limit > 0 {
		q += " LIMIT ?2"
		args = append(args, limit)
	}
	rows, err := db.R().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// distinctiveTokens 尾巴里"像可搜索标识符"的串：路径片段 / 长英文词 / 长命令。
func distinctiveTokens(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '"' || r == '\'' || r == '`' || r == ',' || r == ';' ||
			r == '(' || r == ')' || r == '[' || r == ']' || r == '{' || r == '}' || r == '<' || r == '>'
	})
	var out []string
	for _, f := range fields {
		f = strings.Trim(f, ".,:!?")
		if len(f) < 10 || strings.Count(f, "/") < 1 {
			continue // 只取"带斜杠且够长"的：路径/命令/URL，独特性天然高
		}
		hasLetter := false
		for _, r := range f {
			if r > unicode.MaxASCII {
				hasLetter = false
				break
			}
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				hasLetter = true
			}
		}
		if hasLetter {
			out = append(out, f)
		}
	}
	return out
}

type tailCand struct {
	tok string
	sid string
}

// tailCandidates 尾巴独有 + 全库 FTS 查不到的串，附带它所属的会话。
func tailCandidates(t *testing.T, db *store.DB, limit int) []tailCand {
	t.Helper()
	ids, err := truncatedIDs(db, limit)
	if err != nil {
		t.Fatalf("truncatedIDs 失败（不能静默返回空）：%v", err)
	}
	var out []tailCand
	seen := map[string]bool{}
	for _, id := range ids {
		full, err := db.BlobText(id)
		if err != nil {
			t.Fatalf("BlobText(%d) 失败（不能静默跳过）：%v", id, err)
		}
		if len(full) <= store.InlineMax {
			continue
		}
		var sid string
		if err := db.R().QueryRow(`SELECT session_id FROM events WHERE id = ?1`, id).Scan(&sid); err != nil {
			t.Fatalf("查 session_id 失败（断言不能吞掉 err）：%v", err)
		}
		inline, tail := full[:store.InlineMax], full[store.InlineMax:]
		for _, tok := range distinctiveTokens(tail) {
			if seen[tok] || strings.Contains(inline, tok) {
				continue
			}
			seen[tok] = true
			out = append(out, tailCand{tok: tok, sid: sid})
		}
	}
	return out
}
