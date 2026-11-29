package store

import (
	"database/sql"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/project"
)

// Card 会话卡：一个会话的"一眼摘要"（零模型从 events/sessions 算出）。
//
// 为什么把它做成**表**而不是查询时算：`digest.Outline` 一次要跑 4 条 SQL 扫该会话事件，
// 而召回路径上一轮会算好几次。索引时算一次、写一行，查询只读一行。
type Card struct {
	ID        int64  `json:"id"`
	SessionID string `json:"session_id"`
	Project   string `json:"project"`
	Title     string `json:"title"`
	Digest    string `json:"digest"`
	// Lead 注入首屏那一句（只服务 inject 的 120 rune 窗口；不进 FTS、不参与召回）。
	// 与 Digest 分开是 §82 的结论：读整段的人要"结论段"，注入只要一句能装进窗口的话。
	Lead      string `json:"lead,omitempty"`
	Keywords  string `json:"keywords"`
	Text      string `json:"-"` // 检索正文（title + digest + keywords）
	EventsN   int    `json:"events_n"`
	LastEvent int64  `json:"last_event"`
	TS        int64  `json:"ts"`
	BuiltAt   int64  `json:"built_at"`
}

// CardText 卡片的检索正文（title 放最前：同覆盖下标题命中最该赢）。
func CardText(title, digest, keywords string) string {
	return strings.TrimSpace(strings.Join([]string{title, digest, keywords}, "\n"))
}

// UpsertCard 写/更新一张卡（按 session_id 覆盖）。
//
// 用 ON CONFLICT(session_id) DO UPDATE 而不是先删后插：卡片与 session 是 1:1，
// 删插之间若被并发读会读到"这个会话没有卡"。
func (d *DB) UpsertCard(c Card) (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	if c.Text == "" {
		c.Text = CardText(c.Title, c.Digest, c.Keywords)
	}
	// B0：写路径统一过 Normalize（见 notes.go 同一处注释）
	c.Project = project.Normalize(c.Project)
	now := NowMS()
	res, err := d.w.Exec(`INSERT INTO cards(session_id, project, title, digest, lead, keywords, text, text_bigram,
		events_n, last_event, ts, built_at)
		VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12)
		ON CONFLICT(session_id) DO UPDATE SET
			project=excluded.project, title=excluded.title, digest=excluded.digest,
			lead=excluded.lead,
			keywords=excluded.keywords, text=excluded.text, text_bigram=excluded.text_bigram,
			events_n=excluded.events_n, last_event=excluded.last_event, ts=excluded.ts,
			built_at=excluded.built_at`,
		c.SessionID, c.Project, c.Title, c.Digest, c.Lead, c.Keywords, c.Text,
		Bigrams(Normalize(c.Text)), c.EventsN, c.LastEvent, c.TS, now)
	if err != nil {
		return 0, err
	}
	if id, err := res.LastInsertId(); err == nil && id > 0 {
		return id, nil
	}
	var id int64
	err = d.R().QueryRow(`SELECT id FROM cards WHERE session_id = ?1`, c.SessionID).Scan(&id)
	return id, err
}

// AllSessionIDs 所有未删会话 id（按会话时间倒序）。
//
// 只给“强制重算派生层”用：改了建卡/抽结论句的算法后，卡本身并不过期
// （`CardsNeedingBuild` 只认同会话的事件 id 变大），需要一份全量名单。
func (d *DB) AllSessionIDs() ([]string, error) {
	rows, err := d.R().Query(`SELECT id FROM sessions WHERE deleted_at IS NULL
		ORDER BY started_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		out = append(out, sid)
	}
	return out, rows.Err()
}

// CardsNeedingBuild 需要（重）建卡的会话：没有卡、或卡比会话旧（有新事件）。
//
// 用 last_event（该会话最大事件 id）而不是时间戳：事件 id 单调递增且与写入顺序一致，
// 时间戳会因游标重读、跨机同步而乱。
func (d *DB) CardsNeedingBuild(limit int) ([]string, error) {
	lim := ""
	if limit > 0 {
		lim = " LIMIT " + strconv.Itoa(limit)
	}
	rows, err := d.R().Query(`SELECT s.id FROM sessions s
		LEFT JOIN cards c ON c.session_id = s.id
		WHERE s.deleted_at IS NULL AND (
			c.session_id IS NULL
			OR c.last_event < COALESCE((SELECT MAX(id) FROM events e WHERE e.session_id = s.id), 0)
		)
		ORDER BY s.started_at DESC` + lim)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SessionCardInput 建卡需要的会话侧字段（避免建卡路径再查一遍 sessions）。
type SessionCardInput struct {
	ID        string
	Project   string
	Title     string
	StartedAt int64
}

// SessionCardInputOf 读一个会话的建卡输入（不存在返回 sql.ErrNoRows）。
func (d *DB) SessionCardInputOf(sid string) (SessionCardInput, error) {
	var in SessionCardInput
	err := d.R().QueryRow(`SELECT id, COALESCE(project,''), COALESCE(title,''), started_at
		FROM sessions WHERE id = ?1 AND deleted_at IS NULL`, sid).
		Scan(&in.ID, &in.Project, &in.Title, &in.StartedAt)
	return in, err
}

// EventStatsOf 会话的事件数与该会话最大事件 id（建卡记账用）。
func (d *DB) EventStatsOf(sid string) (n int, last int64, err error) {
	err = d.R().QueryRow(`SELECT COUNT(*), COALESCE(MAX(id),0) FROM events WHERE session_id = ?1`, sid).
		Scan(&n, &last)
	return n, last, err
}

// SetCardLead 写首屏覆盖句（`card build --writer llm` 的回写路径）。
//
// 只动 lead：digest 服务读整段的消费者（reflect 摘要、模型写页的材料），
// 两栅互不影响（docs/bench-tuning.md §82.2）。lead 空 = 回退到 digest，即回滚。
func (d *DB) SetCardLead(sid, lead string) error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`UPDATE cards SET lead = ?2 WHERE session_id = ?1`, sid, strings.TrimSpace(lead))
	return err
}

// ClearCardLeads 清空全部卡的首屏覆盖句（回滚；不重算卡）。返回清了几张。
func (d *DB) ClearCardLeads() (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	res, err := d.w.Exec(`UPDATE cards SET lead = '' WHERE lead <> ''`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CardLeadStats 首屏覆盖句覆盖率（命令回显 / 判据用）。
func (d *DB) CardLeadStats() (with, total int, err error) {
	err = d.R().QueryRow(`SELECT
		(SELECT COUNT(*) FROM cards WHERE lead <> ''),
		(SELECT COUNT(*) FROM cards)`).Scan(&with, &total)
	if err == sql.ErrNoRows {
		err = nil
	}
	return with, total, err
}

// CardsNeedingRefine 需要模型写首屏的卡：lead 还空着，且会话事件数 ≥ minEvents。
//
// 为什么不用"按 ts 倒序全量"：库里有 98 个 ≤2 事件的空间会话，
// 给它们调模型是纯浪费（且它们的"结论"本来就不存在）。
func (d *DB) CardsNeedingRefine(limit, minEvents int) ([]Card, error) {
	if limit <= 0 {
		limit = 1000
	}
	rows, err := d.R().Query(`SELECT id, session_id, project, title, digest, lead, keywords, text,
		events_n, last_event, ts, built_at FROM cards
		WHERE lead = '' AND events_n >= ?1 ORDER BY ts DESC LIMIT ?2`, minEvents, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Card
	for rows.Next() {
		var c Card
		if err := rows.Scan(&c.ID, &c.SessionID, &c.Project, &c.Title, &c.Digest, &c.Lead, &c.Keywords,
			&c.Text, &c.EventsN, &c.LastEvent, &c.TS, &c.BuiltAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// EventIDsOf 会话内全部事件 id（卡片回写侧的引用校验用：模型标的事件必须属于这个会话）。
func (d *DB) EventIDsOf(sid string) ([]int64, error) {
	rows, err := d.R().Query(`SELECT id FROM events WHERE session_id = ?1`, sid)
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
	return out, rows.Err()
}

// CardBySessionID 取一张卡（没有返回 sql.ErrNoRows）。
func (d *DB) CardBySessionID(sid string) (Card, error) {
	var c Card
	err := d.R().QueryRow(`SELECT id, session_id, project, title, digest, lead, keywords, text,
		events_n, last_event, ts, built_at FROM cards WHERE session_id = ?1`, sid).
		Scan(&c.ID, &c.SessionID, &c.Project, &c.Title, &c.Digest, &c.Lead, &c.Keywords, &c.Text,
			&c.EventsN, &c.LastEvent, &c.TS, &c.BuiltAt)
	return c, err
}

// ListCards 列卡（project 空 = 全部），按会话时间倒序。
func (d *DB) ListCards(project string, limit int) ([]Card, error) {
	if limit <= 0 {
		limit = 50
	}
	// 过滤参数归一（见 ListFacts 同一处注释）
	rows, err := d.R().Query(`SELECT id, session_id, project, title, digest, lead, keywords, text,
		events_n, last_event, ts, built_at FROM cards
		WHERE (?1 = '' OR project = ?1) ORDER BY ts DESC LIMIT ?2`, normProject(project), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Card
	for rows.Next() {
		var c Card
		if err := rows.Scan(&c.ID, &c.SessionID, &c.Project, &c.Title, &c.Digest, &c.Lead, &c.Keywords,
			&c.Text, &c.EventsN, &c.LastEvent, &c.TS, &c.BuiltAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CardCoverage 建卡覆盖率（doctor 报"派生层过期"用）。
func (d *DB) CardCoverage() (with, total int, err error) {
	err = d.R().QueryRow(`SELECT
		(SELECT COUNT(*) FROM cards c JOIN sessions s ON s.id = c.session_id WHERE s.deleted_at IS NULL),
		(SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL)`).Scan(&with, &total)
	if err == sql.ErrNoRows {
		err = nil
	}
	return with, total, err
}

// CardsByIDs 按 card id 批量取卡（召回侧一次取 200 条，避免 N+1）。
func (d *DB) CardsByIDs(ids []int64) (map[int64]Card, error) {
	out := make(map[int64]Card, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	q := `SELECT id, session_id, project, title, digest, lead, keywords, text, events_n, last_event, ts, built_at
		FROM cards WHERE id IN (` + placeholdersN(len(ids)) + `)`
	rows, err := d.R().Query(q, int64Args(ids)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var c Card
		if err := rows.Scan(&c.ID, &c.SessionID, &c.Project, &c.Title, &c.Digest, &c.Lead, &c.Keywords,
			&c.Text, &c.EventsN, &c.LastEvent, &c.TS, &c.BuiltAt); err != nil {
			return out, err
		}
		out[c.ID] = c
	}
	return out, rows.Err()
}

// int64Args 便于把 []int64 展开成 ...any。
func int64Args(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// CardsBySessionIDs 按会话 id 批量取卡（注入路径用：最多 3 个会话）。
func (d *DB) CardsBySessionIDs(sids []string) (map[string]Card, error) {
	out := make(map[string]Card, len(sids))
	if len(sids) == 0 {
		return out, nil
	}
	q := `SELECT id, session_id, project, title, digest, lead, keywords, text, events_n, last_event, ts, built_at
		FROM cards WHERE session_id IN (` + placeholdersN(len(sids)) + `)`
	args := make([]any, len(sids))
	for i, s := range sids {
		args[i] = s
	}
	rows, err := d.R().Query(q, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var c Card
		if err := rows.Scan(&c.ID, &c.SessionID, &c.Project, &c.Title, &c.Digest, &c.Lead, &c.Keywords,
			&c.Text, &c.EventsN, &c.LastEvent, &c.TS, &c.BuiltAt); err != nil {
			return out, err
		}
		out[c.SessionID] = c
	}
	return out, rows.Err()
}
