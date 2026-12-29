package store

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Page 是一"页"：一个问题的常驻答案 + 成员会话。
//
// 这是 v1 schema 就设计好、但一直 0 行的那套结构（pages/page_revisions），
// v10 把它的写入路径接上了。与笔记的分工是硬边界：
//   - note = 一句结论，自带真值，回答"我们定过什么"
//   - page = 一个问题的常驻答案，成员是会话，回答"这件事牵涉哪些会话、总之如何"
//
// 页的 Question 是它的身份（"这个项目的构建/测试惯例是什么"），
// ContentMD 是答案正文，Revision/Pinned 保证"人改过的页不会被模型覆盖"。
type Page struct {
	ID        int64    `json:"id"`
	Project   string   `json:"project"`
	Folder    string   `json:"folder"`
	Slug      string   `json:"slug"`
	Question  string   `json:"question"`
	ContentMD string   `json:"content_md"`
	Keywords  string   `json:"keywords"`
	Revision  int      `json:"revision"`
	Pinned    bool     `json:"pinned"`
	Model     string   `json:"model,omitempty"`
	Source    string   `json:"source"` // manual | cluster | model
	Stale     bool     `json:"stale"`
	Sessions  []string `json:"sessions,omitempty"`
	UpdatedAt int64    `json:"updated_at"`
}

// PageSources 合法的来源（manual=人写 / cluster=零模型聚类派生 / model=pro 档模型写）。
var PageSources = []string{"manual", "cluster", "model"}

// ValidPageSource 校验来源。
func ValidPageSource(s string) bool { return contains(PageSources, s) }

// PageMaxBytes 单页正文上限。页是"一页纸"，不是文档。
const PageMaxBytes = 16 << 10

// PageBigram 页的 bigram 预切（问题 + 正文 + 关键词，与查询侧同一套归一化）。
func PageBigram(p Page) string {
	return Bigrams(Normalize(p.Question + " " + p.ContentMD + " " + p.Keywords))
}

func nowMS() int64 { return time.Now().UnixMilli() }

// slugify 从问题自动生成 slug（人不用手填；重复时 AddPage 追加序号）。
//
// **必须确定性**：slug 是跨机器同步的认领键（ux_pages 是 project+folder+slug）。
// 第一版对纯中文问题回落成 `p<时间戳>` —— 同一句问题在两台机器上会生成两个不同 slug，
// 同步时互相认不出来，页会重复出现。现在改成"ASCII 部分 + 问题哈希前 8 位"。
func slugify(q string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(q) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case r > 127:
			// 中文不转拼音：slug 只是给人看的稳定标识，直接用数字兜底
			continue
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
		if b.Len() >= 48 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) < 3 {
		// 纯中文/纯符号的问题：用问题本身的哈希（同句 → 同 slug，跨机器一致）
		s = "p" + shortHash(q)
	}
	return s
}

// shortHash 问题的稳定短哈希（FNV-1a 64，取 8 位十六进制）。
//
// 不用 crypto：这里只需要"同输入同输出、跨机器一致、碰撞概率足够低"，
// 而且要快（写页路径上会调）。
func shortHash(s string) string {
	const (
		offset = 1469598103934665603
		prime  = 1099511628211
	)
	h := uint64(offset)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime
	}
	return fmt.Sprintf("%08x", uint32(h>>16))
}

// AddPage 新建一页（成员会话一并写入）。
func (d *DB) AddPage(p Page) (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	p.Question = strings.TrimSpace(p.Question)
	if p.Question == "" {
		return 0, fmt.Errorf("page question（页标题）不能为空：它是这一页的身份")
	}
	if p.Project == "" {
		p.Project = "*"
	}
	if p.Folder == "" {
		p.Folder = "/"
	}
	if p.Slug == "" {
		p.Slug = slugify(p.Question)
	}
	if p.Source == "" {
		p.Source = "manual"
	}
	if !ValidPageSource(p.Source) {
		return 0, fmt.Errorf("未知 page source：%s", p.Source)
	}
	p.ContentMD = truncateBytes(p.ContentMD, PageMaxBytes)
	ts := nowMS()
	tx, err := d.w.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// slug 冲突时追加 -2/-3（同一目录下 slug 唯一，这是 v1 就定的约束）
	slug := p.Slug
	for i := 2; ; i++ {
		var one int
		err := tx.QueryRow(`SELECT 1 FROM pages WHERE project=? AND folder=? AND slug=?`,
			p.Project, p.Folder, slug).Scan(&one)
		if err == sql.ErrNoRows {
			break
		}
		if err != nil {
			return 0, err
		}
		slug = fmt.Sprintf("%s-%d", p.Slug, i)
	}
	res, err := tx.Exec(`INSERT INTO pages(project, folder, slug, question, content_md, keywords,
		source, revision, pinned, model, updated_at, stale) VALUES (?,?,?,?,?,?,?,1,?,?,?,0)`,
		p.Project, p.Folder, slug, p.Question, p.ContentMD, p.Keywords, p.Source,
		boolInt(p.Pinned), p.Model, ts)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	// text_bigram 单独更新（FK 触发器已把页写进 FTS，这一步会再触发一次 au，代价可忽略）
	if _, err := tx.Exec(`UPDATE pages SET text_bigram=? WHERE id=?`, PageBigram(p), id); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO page_revisions(page_id, revision, content_md, author, created_at)
		VALUES (?,1,?,?,?)`, id, p.ContentMD, pageAuthor(p.Source), ts); err != nil {
		return 0, err
	}
	if err := writePageSessions(tx, id, p.Sessions); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func pageAuthor(source string) string {
	if source == "" || source == "manual" {
		return "human"
	}
	return "model:" + source
}

func writePageSessions(tx *sql.Tx, pageID int64, sessions []string) error {
	if _, err := tx.Exec(`DELETE FROM page_sessions WHERE page_id = ?`, pageID); err != nil {
		return err
	}
	seen := map[string]struct{}{}
	for _, sid := range sessions {
		sid = strings.TrimSpace(sid)
		if sid == "" {
			continue
		}
		if _, dup := seen[sid]; dup {
			continue
		}
		seen[sid] = struct{}{}
		if _, err := tx.Exec(`INSERT INTO page_sessions(page_id, session_id) VALUES (?,?)`, pageID, sid); err != nil {
			return err
		}
	}
	return nil
}

// PagePatch 局部更新（零值=不改；Sessions 为 nil 时不动成员）。
type PagePatch struct {
	Question  string
	ContentMD string
	Keywords  string
	Sessions  []string
	Pinned    *bool
	Author    string
}

// UpdatePage 改一页：revision +1，并留一条 page_revisions 历史（v1 就有的设计，
// 之前没有写入路径，现在接上 —— 页的价值就在于"这句话是谁、什么时候写下的"）。
func (d *DB) UpdatePage(id int64, p PagePatch) (bool, error) {
	if d.w == nil {
		return false, ErrReadOnly
	}
	cur, err := d.PageByID(id)
	if err != nil || cur == nil {
		return false, err
	}
	if p.Question != "" {
		cur.Question = strings.TrimSpace(p.Question)
	}
	if p.ContentMD != "" {
		cur.ContentMD = truncateBytes(p.ContentMD, PageMaxBytes)
	}
	if p.Keywords != "" {
		cur.Keywords = p.Keywords
	}
	if p.Pinned != nil {
		cur.Pinned = *p.Pinned
	}
	if p.Sessions != nil {
		cur.Sessions = p.Sessions
	}
	rev := cur.Revision + 1
	ts := nowMS()
	author := p.Author
	if author == "" {
		author = "human"
	}
	tx, err := d.w.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE pages SET question=?, content_md=?, keywords=?, text_bigram=?,
		revision=?, pinned=?, updated_at=? WHERE id=?`,
		cur.Question, cur.ContentMD, cur.Keywords, PageBigram(*cur), rev, boolInt(cur.Pinned), ts, id); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO page_revisions(page_id, revision, content_md, author, created_at)
		VALUES (?,?,?,?,?)`, id, rev, cur.ContentMD, author, ts); err != nil {
		return false, err
	}
	if p.Sessions != nil {
		if err := writePageSessions(tx, id, cur.Sessions); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// PageRev 一页的一个历史版本（page_revisions 的一行）。
//
// 只给"谁、什么时候、多长"：正文可能 16 KB，列版本时不整段搬出来
// （界面上要看某一版是在 M4 的 diff 视图里做）。
type PageRev struct {
	Revision  int    `json:"revision"`
	Author    string `json:"author"`
	CreatedAt int64  `json:"created_at"`
	Bytes     int    `json:"bytes"`
}

// PageRevisions 列一页的历史版本（新的在前）。
func (d *DB) PageRevisions(pageID int64, limit int) ([]PageRev, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.r[0].Query(`SELECT revision, COALESCE(author,''), created_at,
		length(CAST(content_md AS BLOB)) FROM page_revisions WHERE page_id = ?
		ORDER BY revision DESC LIMIT ?`, pageID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PageRev
	for rows.Next() {
		var r PageRev
		if err := rows.Scan(&r.Revision, &r.Author, &r.CreatedAt, &r.Bytes); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PageRevContent 某一版的历史正文（看历史/算 diff 用）。
//
// PageRevisions 只给字节数（列版本时搬 16 KB 正文没意义），但"看这一版写了什么"
// 与"跟现在差在哪"必须能拿到正文，所以单开一个出口。
type PageRevContent struct {
	Revision  int    `json:"revision"`
	ContentMD string `json:"content_md"`
	Author    string `json:"author"`
	CreatedAt int64  `json:"created_at"`
}

// PageRevisionContent 取一页的某一版正文；没有这一版返回 ok=false。
func (d *DB) PageRevisionContent(pageID int64, revision int) (PageRevContent, bool, error) {
	var c PageRevContent
	err := d.r[0].QueryRow(`SELECT revision, content_md, COALESCE(author,''), created_at
		FROM page_revisions WHERE page_id = ? AND revision = ?`, pageID, revision).
		Scan(&c.Revision, &c.ContentMD, &c.Author, &c.CreatedAt)
	if err == sql.ErrNoRows {
		return PageRevContent{}, false, nil
	}
	if err != nil {
		return PageRevContent{}, false, err
	}
	return c, true, nil
}

// ListPages 按更新时间倒序列页；project 为空/“*”时不筛项目。
func (d *DB) ListPages(project string, limit int) ([]Page, error) {
	if limit <= 0 {
		limit = 100
	}
	q := `SELECT ` + pageCols + ` FROM pages`
	var args []any
	if project != "" && project != "*" {
		q += ` WHERE project IN (?1, '*')`
		args = append(args, project)
	}
	q += ` ORDER BY updated_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.r[0].Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Page
	var ids []int64
	for rows.Next() {
		p, err := scanPage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
		ids = append(ids, p.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	mem, err := d.pageSessionsOf(ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Sessions = mem[out[i].ID]
	}
	return out, nil
}

func scanPage(rows interface{ Scan(...any) error }) (Page, error) {
	var p Page
	var pinned, stale int
	err := rows.Scan(&p.ID, &p.Project, &p.Folder, &p.Slug, &p.Question, &p.ContentMD, &p.Keywords,
		&p.Source, &p.Revision, &pinned, &p.Model, &p.UpdatedAt, &stale)
	if err != nil {
		return p, err
	}
	p.Pinned = pinned == 1
	p.Stale = stale == 1
	if p.Source == "" {
		p.Source = "manual"
	}
	return p, nil
}

const pageCols = `id, project, folder, slug, question, content_md, keywords, source, revision,
	pinned, COALESCE(model,''), updated_at, stale`

// PageByID 取一页（不存在返回 nil, nil）。
func (d *DB) PageByID(id int64) (*Page, error) {
	row := d.r[0].QueryRow(`SELECT `+pageCols+` FROM pages WHERE id = ?`, id)
	p, err := scanPage(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	mem, err := d.pageSessionsOf([]int64{id})
	if err != nil {
		return nil, err
	}
	p.Sessions = mem[id]
	return &p, nil
}

func (d *DB) pageSessionsOf(ids []int64) (map[int64][]string, error) {
	out := map[int64][]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := d.r[0].Query(`SELECT page_id, session_id FROM page_sessions
		WHERE page_id IN (`+placeholdersN(len(ids))+`) ORDER BY page_id, weight DESC, session_id`,
		anySlice(ids)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pid int64
		var sid string
		if err := rows.Scan(&pid, &sid); err != nil {
			return nil, err
		}
		out[pid] = append(out[pid], sid)
	}
	return out, rows.Err()
}

// PagesByIDs 批量取页（召回打分的 Go 侧要用），成员会话一并带出。
func (d *DB) PagesByIDs(ids []int64) (map[int64]Page, error) {
	out := map[int64]Page{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := d.r[0].Query(`SELECT `+pageCols+` FROM pages WHERE id IN (`+
		placeholdersN(len(ids))+`)`, anySlice(ids)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanPage(rows)
		if err != nil {
			return nil, err
		}
		out[p.ID] = p
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	mem, err := d.pageSessionsOf(ids)
	if err != nil {
		return nil, err
	}
	for id, p := range out {
		p.Sessions = mem[id]
		out[id] = p
	}
	return out, nil
}

// DeletePage 删一页（成员与修订一并删，不动会话本身）。
func (d *DB) DeletePage(id int64) (bool, error) {
	if d.w == nil {
		return false, ErrReadOnly
	}
	tx, err := d.w.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM page_sessions WHERE page_id = ?`,
		`DELETE FROM page_revisions WHERE page_id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return false, err
		}
	}
	res, err := tx.Exec(`DELETE FROM pages WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, tx.Commit()
}

// ReindexPages 重算 text_bigram（改过归一化规则后跑一次）。
func (d *DB) ReindexPages() (int, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	pages, err := d.ListPages("", 100000)
	if err != nil {
		return 0, err
	}
	for _, p := range pages {
		if _, err := d.w.Exec(`UPDATE pages SET text_bigram=? WHERE id=?`, PageBigram(p), p.ID); err != nil {
			return 0, err
		}
	}
	return len(pages), nil
}

// PagesHealth 页层健康（doctor 用）。
type PagesHealth struct {
	Total        int
	NoSessions   int     // 没有成员会话的页（摘要孤岛：命中后无从下钻）
	NoBigram     int     // text_bigram 为空（迁移后没回填）
	StaleCount   int     // stale=1（正文可能过期）
	StaleSession []int64 // 成员会话已不在库里
	LastUpdate   int64
}

// PagesHealth 统计页层健康。
func (d *DB) PagesHealth() (PagesHealth, error) {
	var h PagesHealth
	err := d.r[0].QueryRow(`SELECT count(*),
		coalesce(sum(text_bigram IS NULL OR text_bigram = ''), 0),
		coalesce(sum(stale), 0),
		coalesce(max(updated_at), 0) FROM pages`).Scan(&h.Total, &h.NoBigram, &h.StaleCount, &h.LastUpdate)
	if err != nil && err != sql.ErrNoRows {
		return h, err
	}
	if err := d.r[0].QueryRow(`SELECT count(*) FROM pages p
		WHERE NOT EXISTS (SELECT 1 FROM page_sessions ps WHERE ps.page_id = p.id)`).
		Scan(&h.NoSessions); err != nil && err != sql.ErrNoRows {
		return h, err
	}
	rows, err := d.r[0].Query(`SELECT DISTINCT ps.page_id FROM page_sessions ps
		WHERE NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = ps.session_id)
		ORDER BY ps.page_id LIMIT 20`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return h, nil // v10 之前的老库
		}
		return h, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return h, err
		}
		h.StaleSession = append(h.StaleSession, id)
	}
	sort.Slice(h.StaleSession, func(i, j int) bool { return h.StaleSession[i] < h.StaleSession[j] })
	return h, rows.Err()
}

// truncateBytes 按字节截断并去掉被切坏的多字节尾巴（与 notes 的截断口径一致）。
func truncateBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for len(s) > 0 {
		r := s[len(s)-1]
		if r < 0x80 || r >= 0xC0 { // ASCII 或 UTF-8 起始字节 → 可以停
			break
		}
		s = s[:len(s)-1]
	}
	return s
}

func anySlice(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// PageMatch 页匹配候选（「页通道」用：查询词 vs 页的 question+keywords，命中就把成员补进来）。
type PageMatch struct {
	ID       int64
	Question string
	Keywords string
	Members  []string // 按页内 weight 降序
}

// PageMatchCandidates 全部页的 (id, question, keywords, 成员)。
//
// 为什么整表读出：页是"主题聚合"，一张库通常只有几十条（本机 21 条），
// 而匹配要用查询词做子串比 —— 走 FTS 反而要多拼一套查询语法。
func (d *DB) PageMatchCandidates() ([]PageMatch, error) {
	rows, err := d.r[0].Query(`SELECT id, COALESCE(question,''), COALESCE(keywords,'') FROM pages ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PageMatch
	idx := map[int64]int{}
	for rows.Next() {
		var p PageMatch
		if err := rows.Scan(&p.ID, &p.Question, &p.Keywords); err != nil {
			return nil, err
		}
		idx[p.ID] = len(out)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(out))
	for _, p := range out {
		ids = append(ids, p.ID)
	}
	mem, err := d.pageSessionsOf(ids)
	if err != nil {
		return nil, err
	}
	for id, sids := range mem {
		if i, ok := idx[id]; ok {
			out[i].Members = sids
		}
	}
	return out, nil
}
