package store

import (
	"database/sql"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/redact"
)

// 存量明文清理（`mnemo redact`）与增量扫描（维护顺手做）。
//
// 为什么要两套：新事件在 InsertEvents 入库时就打码了，但**老库**里已经躺着的明文
// 不会自己消失。所以：
//
//	增量扫描（RedactScanEventsAfter）  维护每轮扫 5000 条新事件，只数不改，结果进 meta；
//	全量清理（RedactScan + apply）     用户显式跑 `mnemo redact --apply`，把命中的行改掉。
//
// 打码必须**连派生列一起改**（text_norm / text_bigram / q_norm…）：FTS 与 trigram 是
// external content 表，只改原文不动派生列，明文还躺在索引里，一条 MATCH 就能查回来 ——
// 那等于打了个寂寞。schema 里那几张表的 UPDATE 触发器正是为此存在。

// RedactTable 一张表的清理结果。
type RedactTable struct {
	Scanned int `json:"scanned"`
	Hit     int `json:"hit"`   // 命中且需要改的行数
	Rows    int `json:"rows"`  // 实际改写的行数（apply=false 时恒为 0）
	Masks   int `json:"masks"` // 打码了多少处
}

// RedactReport 一次扫描/清理的结果。
type RedactReport struct {
	Applied   bool                    `json:"applied"`
	Tables    map[string]*RedactTable `json:"tables"`
	ByPattern map[string]int          `json:"by_pattern,omitempty"`
	Hits      int                     `json:"hits"`
	// Samples 几段**已打码**的上下文（`mnemo redact --sample 5`）：
	// 让人能判断"这到底是真凭据还是误伤"，而不用把 key 打到屏幕上。
	Samples []string `json:"samples,omitempty"`
}

// RedactScan 全量扫描（apply=false 只数，true 直接改写）。
//
// eventLimit > 0 时只扫 events 的前 N 行（大库上先看个样本），其余表全扫（它们小）。
func (d *DB) RedactScan(apply bool, eventLimit, sample int) (RedactReport, error) {
	rep := RedactReport{Applied: apply, Tables: map[string]*RedactTable{}, ByPattern: map[string]int{}}
	if apply && d.w == nil {
		return rep, ErrReadOnly
	}
	// events：text → 重算 text_norm（实体列，Go Normalize）；**events_cjk 是 contentless 索引，要跟着重写**
	q := `SELECT id, text FROM events`
	args := []any{}
	if eventLimit > 0 {
		q += ` LIMIT ?1`
		args = append(args, eventLimit)
	}
	if err := d.scanRedactRows("events", q, args, &rep, apply, sample, func(id int64, cols []string) []any {
		return []any{cols[0], Normalize(cols[0])}
	}, func(tx *sql.Tx, id int64, args []any) error {
		// 先删旧行再插新行：contentless FTS5 不支持 UPDATE/'delete' 命令
		if _, err := tx.Exec(`DELETE FROM events_cjk WHERE rowid = ?1`, id); err != nil {
			return err
		}
		bg := Bigrams(args[1].(string))
		if bg == "" {
			return nil
		}
		_, err := tx.Exec(`INSERT INTO events_cjk(rowid, text_bigram) VALUES (?1,?2)`, id, bg)
		return err
	}, `UPDATE events SET text=?1, text_norm=?2 WHERE id=?3`); err != nil {
		return rep, err
	}

	// cards：text → text_bigram
	if err := d.scanRedactRows("cards", `SELECT id, text FROM cards`, nil, &rep, apply, sample, func(id int64, cols []string) []any {
		return []any{cols[0], NoteBigram(cols[0])}
	}, nil, `UPDATE cards SET text=?1, text_bigram=?2 WHERE id=?3`); err != nil {
		return rep, err
	}
	// notes：text → text_bigram
	if err := d.scanRedactRows("notes", `SELECT id, text FROM notes`, nil, &rep, apply, sample, func(id int64, cols []string) []any {
		return []any{cols[0], NoteBigram(cols[0])}
	}, nil, `UPDATE notes SET text=?1, text_bigram=?2 WHERE id=?3`); err != nil {
		return rep, err
	}
	// pages：question / content_md / keywords → text_bigram（PageBigram 是三列拼起来切的）
	if err := d.scanRedactRows("pages", `SELECT id, question, content_md, keywords FROM pages`, nil, &rep, apply,
		sample, func(id int64, cols []string) []any {
			bigram := PageBigram(Page{Question: cols[0], ContentMD: cols[1], Keywords: cols[2]})
			return []any{cols[0], cols[1], cols[2], bigram}
		}, nil, `UPDATE pages SET question=?1, content_md=?2, keywords=?3, text_bigram=?4 WHERE id=?5`); err != nil {
		return rep, err
	}
	// doc_chunks：text → text_bigram
	if err := d.scanRedactRows("doc_chunks", `SELECT id, text FROM doc_chunks`, nil, &rep, apply, sample, func(id int64, cols []string) []any {
		return []any{cols[0], NoteBigram(cols[0])}
	}, nil, `UPDATE doc_chunks SET text=?1, text_bigram=?2 WHERE id=?3`); err != nil {
		return rep, err
	}
	// session_queries：q → q_norm / q_bigram（合成问也是"用户会怎么问"，同样不该留明文）
	if err := d.scanRedactRows("session_queries", `SELECT id, q FROM session_queries`, nil, &rep, apply, sample, func(id int64, cols []string) []any {
		norm := Normalize(cols[0])
		return []any{cols[0], norm, Bigrams(norm)}
	}, nil, `UPDATE session_queries SET q=?1, q_norm=?2, q_bigram=?3 WHERE id=?4`); err != nil {
		return rep, err
	}
	return rep, nil
}

// scanRedactRows 通用扫描器：逐行打码，命中则（可选）改写。
//
// rebuild 收到"打码后的可见列"，返回 UPDATE 的参数（派生列由它重算）；
// updateSQL 的参数顺序必须是 rebuild 的返回值 + id。
// after（可为 nil）在 UPDATE 之后、同一事务里跑：给"不在表上"的派生索引用（events_cjk）。
func (d *DB) scanRedactRows(name, query string, args []any, rep *RedactReport, apply bool, sample int,
	rebuild func(id int64, redacted []string) []any,
	after func(tx *sql.Tx, id int64, args []any) error, updateSQL string) error {
	rows, err := d.r[0].Query(query, args...)
	if err != nil {
		return err
	}
	type pending struct {
		id   int64
		args []any
	}
	var todo []pending
	t := rep.Tables[name]
	if t == nil {
		t = &RedactTable{}
		rep.Tables[name] = t
	}
	for rows.Next() {
		var idBox int64
		dest := []any{&idBox}
		boxed := make([]*string, 0, 3)
		for i := 0; i < colCount(name); i++ {
			s := new(string)
			boxed = append(boxed, s)
			dest = append(dest, s)
		}
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return err
		}
		id := idBox
		changed := 0
		redactedCols := make([]string, len(boxed))
		for i, s := range boxed {
			out, n := redact.Apply(*s)
			redactedCols[i] = out
			changed += n
			if n > 0 {
				for _, nm := range redact.Hits(*s) {
					rep.ByPattern[nm]++
				}
			}
		}
		rep.Hits += changed
		t.Scanned++
		if changed == 0 {
			continue
		}
		t.Hit++
		if sample > 0 && len(rep.Samples) < sample {
			// 打码后的上下文：能判断"真凭据还是误伤"，但 key 本身已经不在里面了
			rep.Samples = append(rep.Samples, name+": "+preview(firstNonEmpty(redactedCols), 140))
		}
		if apply {
			todo = append(todo, pending{id: id, args: rebuild(id, redactedCols)})
			t.Masks += changed
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if !apply || len(todo) == 0 {
		return nil
	}
	tx, err := d.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(updateSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, p := range todo {
		args := append(append([]any{}, p.args...), p.id)
		if _, err := stmt.Exec(args...); err != nil {
			return err
		}
		if after != nil {
			if err := after(tx, p.id, p.args); err != nil {
				return err
			}
		}
		t.Rows++
	}
	return tx.Commit()
}

// preview 单行预览（压掉空白/换行，截断）。
func preview(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// firstNonEmpty 取第一个非空列（pages 的三列里命中可能只在 content_md）。
func firstNonEmpty(cols []string) string {
	for _, c := range cols {
		if strings.TrimSpace(c) != "" {
			return c
		}
	}
	return ""
}

// colCount 每张表"id 之后的文本列个数"（与 RedactScan 里的 SELECT 列一一对应）。
func colCount(table string) int {
	switch table {
	case "pages":
		return 3 // question, content_md, keywords
	default:
		return 1
	}
}

// RedactScanEventsAfter 增量扫描（只数不改）：维护每轮扫一小批新事件，
// 把"库里还有多少明文"变成一个会自己收敛的数字。
func (d *DB) RedactScanEventsAfter(cursor int64, limit int) (scanned, hits int64, maxID int64, byPattern map[string]int, err error) {
	byPattern = map[string]int{}
	if limit <= 0 {
		limit = 5000
	}
	rows, err := d.r[0].Query(`SELECT id, text FROM events WHERE id > ?1 ORDER BY id LIMIT ?2`, cursor, limit)
	if err != nil {
		return 0, 0, cursor, byPattern, err
	}
	defer rows.Close()
	maxID = cursor
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			return scanned, hits, maxID, byPattern, err
		}
		scanned++
		maxID = id
		if n := redact.Count(text); n > 0 {
			hits += int64(n)
			for _, name := range redact.Hits(text) {
				byPattern[name]++
			}
		}
	}
	return scanned, hits, maxID, byPattern, rows.Err()
}

// meta 键（增量扫描游标与结果）。放这里是因为只有这个文件读写它们。
const (
	MetaRedactCursor = "redact_scan_upto" // 已扫到的最大事件 id
	MetaRedactHits   = "redact_hits"      // 累计命中条数
	MetaRedactAt     = "redact_scanned_at"
)

// MarkRedactScanned 记录增量扫描进度。
func (d *DB) MarkRedactScanned(upto int64, hits int64) error {
	if err := d.MetaSet(MetaRedactCursor, strconv.FormatInt(upto, 10)); err != nil {
		return err
	}
	if err := d.MetaSet(MetaRedactHits, strconv.FormatInt(hits, 10)); err != nil {
		return err
	}
	return d.MetaSet(MetaRedactAt, strconv.FormatInt(NowMS(), 10))
}

// RedactProgress 读增量扫描进度（doctor 用）。
func (d *DB) RedactProgress() (upto int64, hits int64, at int64, err error) {
	get := func(k string) int64 {
		v, err := d.MetaGet(k)
		if err != nil || v == "" {
			return 0
		}
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	}
	return get(MetaRedactCursor), get(MetaRedactHits), get(MetaRedactAt), nil
}
