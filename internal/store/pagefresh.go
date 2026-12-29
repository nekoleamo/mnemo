package store

import (
	"database/sql"
	"fmt"
)

// 页的新鲜度：成员会话在页更新之后又长出新内容 ⇒ 这一页"可能过期了"。
//
// 为什么只标记、不自动重写人工页：pinned 的语义就是"人定过"。自动重写会让人不敢再改页
// （"我改完它下次又变回去"），这比"内容稍旧"更糟。派生页（source=cluster）可以安全重写 ——
// 它们的正文本来就是机器拼的。

// PageStaleness 一页的新鲜度判定依据。
type PageStaleness struct {
	PageID      int64
	Source      string
	Pinned      bool
	Stale       bool
	NewEvents   int // 页更新之后成员会话新增的事件数
	UpdatedAt   int64
	NewestEvent int64 // 成员会话里最新一条事件的时间（没有则 0）
}

// PageStaleness 逐页算新鲜度（只算有成员会话的页）。
func (d *DB) PageStaleness() ([]PageStaleness, error) {
	rows, err := d.r[0].Query(`
		SELECT p.id, p.source, p.pinned, p.stale, p.updated_at,
		       COALESCE(SUM(CASE WHEN e.ts > p.updated_at THEN 1 ELSE 0 END), 0) AS new_events,
		       COALESCE(MAX(e.ts), 0) AS newest
		FROM pages p
		JOIN page_sessions ps ON ps.page_id = p.id
		LEFT JOIN events e ON e.session_id = ps.session_id
		GROUP BY p.id
		ORDER BY new_events DESC, p.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PageStaleness
	for rows.Next() {
		var s PageStaleness
		var pinned, stale int
		if err := rows.Scan(&s.PageID, &s.Source, &pinned, &stale, &s.UpdatedAt, &s.NewEvents, &s.NewestEvent); err != nil {
			return nil, err
		}
		s.Pinned = pinned == 1
		s.Stale = stale == 1
		out = append(out, s)
	}
	return out, rows.Err()
}

// SetPageStale 打/清过期标记（只动 stale 列，不动 revision —— 它不是一次内容修改）。
func (d *DB) SetPageStale(id int64, stale bool) error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`UPDATE pages SET stale = ? WHERE id = ?`, boolInt(stale), id)
	return err
}

// OrphanClusterPages 派生页里"成员会话已经全被删掉"的那些（重建时该清理）。
func (d *DB) OrphanClusterPages() ([]int64, error) {
	rows, err := d.r[0].Query(`SELECT p.id FROM pages p
		WHERE p.source = 'cluster'
		  AND NOT EXISTS (
		    SELECT 1 FROM page_sessions ps JOIN sessions s ON s.id = ps.session_id
		    WHERE ps.page_id = p.id)`)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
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

// UpsertClusterPages 增量更新派生页：**尽量保住页 id**。
//
// 与 ReplaceClusterPages 的区别（这是 F5 的核心）：
//   - Replace 是"删光重建" —— 页 id 每次都变，于是 `note → page` 引用、`reflect` 的证据链、
//     任何收藏/外链都会在每次重建后失效；
//   - Upsert 先按"成员重叠度"给新簇找旧页：新簇的成员里 ≥50% 已经属于某个旧派生页，
//     就复用那个页的 id（正文/成员/关键词更新，revision+1），否则新建；
//     最后把这一轮没被匹配到的旧派生页删掉。
//
// 为什么用成员重叠而不是"标题词签名"：标题词会随语料漂移（多一个会话就可能多一个词），
// 而成员集合是"这批会话"，它才是簇的身份。阈值 50% 是保守选择：宁可多建一页，
// 也不要把两个不同主题的簇合并到同一页 id 上。
func (d *DB) UpsertClusterPages(pages []Page) (added, updated, removed int, err error) {
	if d.w == nil {
		return 0, 0, 0, ErrReadOnly
	}
	tx, err := d.w.Begin()
	if err != nil {
		return 0, 0, 0, err
	}
	defer tx.Rollback()

	// 1) 现有派生页 + 成员集合
	type oldPage struct {
		id       int64
		revision int
		members  map[string]struct{}
	}
	old := map[int64]*oldPage{}
	rows, err := tx.Query(`SELECT id, COALESCE(revision,1) FROM pages WHERE source = 'cluster'`)
	if err != nil {
		return 0, 0, 0, err
	}
	for rows.Next() {
		var id int64
		var rev int
		if err := rows.Scan(&id, &rev); err != nil {
			rows.Close()
			return 0, 0, 0, err
		}
		old[id] = &oldPage{id: id, revision: rev, members: map[string]struct{}{}}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, 0, err
	}
	rows, err = tx.Query(`SELECT page_id, session_id FROM page_sessions WHERE page_id IN (SELECT id FROM pages WHERE source='cluster')`)
	if err != nil {
		return 0, 0, 0, err
	}
	for rows.Next() {
		var pid int64
		var sid string
		if err := rows.Scan(&pid, &sid); err != nil {
			rows.Close()
			return 0, 0, 0, err
		}
		if p, ok := old[pid]; ok {
			p.members[sid] = struct{}{}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, 0, err
	}

	// 2) 先算匹配（成员重叠 ≥50%），再动手改 —— 顺序很重要：
	//    以前是"边改边匹配"，第一个页改了 slug 就可能撞上另一个还没处理的旧页
	//    （pages 上有 UNIQUE(project, folder, slug)，实测直接报错）。
	match := make([]int64, len(pages))
	used := map[int64]bool{}
	for i, p := range pages {
		bestID, bestRatio := int64(0), 0.0
		for id, op := range old {
			if used[id] || len(p.Sessions) == 0 {
				continue
			}
			hit := 0
			for _, sid := range p.Sessions {
				if _, ok := op.members[sid]; ok {
					hit++
				}
			}
			if r := float64(hit) / float64(len(p.Sessions)); r > bestRatio {
				bestID, bestRatio = id, r
			}
		}
		if bestID != 0 && bestRatio >= 0.5 {
			match[i] = bestID
			used[bestID] = true
		}
	}

	// 3) 这一轮没被匹配到的旧派生页先删掉（重复建设的旧页会挡住 slug 唯一约束）
	for id := range old {
		if used[id] {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM page_sessions WHERE page_id = ?`, id); err != nil {
			return added, updated, removed, err
		}
		if _, err := tx.Exec(`DELETE FROM pages WHERE id = ?`, id); err != nil {
			return added, updated, removed, err
		}
		removed++
	}

	// 4a) 先把"要更新的页"的 slug 改成临时唯一值。
	//
	//   为什么必须两段式：slug 有 UNIQUE(project, folder, slug)，而新 slug 可能正好等于
	//   另一张**也参与更新**的旧页的 slug（它就是那张页改名前占着的）。一段式更新时，
	//   谁先谁后就决定成败 —— 实测报了 UNIQUE constraint failed。
	for i, p := range pages {
		id := match[i]
		if id == 0 || p.Question == "" {
			continue
		}
		if _, err := tx.Exec(`UPDATE pages SET slug = ? WHERE id = ?`, "tmp-"+itoaSmall(int(id)), id); err != nil {
			return added, updated, removed, err
		}
	}

	// 4b) 更新 / 新增（slug 撞车时加后缀：同一批里两个簇算出同一个 slug 是可能的）
	ts := nowMS()
	taken := map[string]bool{}
	for i, p := range pages {
		if p.Question == "" {
			continue
		}
		if p.Project == "" {
			p.Project = "*"
		}
		if p.Folder == "" {
			p.Folder = "/"
		}
		slug := slugify(p.Question)
		for k := 2; taken[p.Project+"|"+p.Folder+"|"+slug]; k++ {
			slug = slugify(p.Question) + "-" + itoaSmall(k)
		}
		taken[p.Project+"|"+p.Folder+"|"+slug] = true

		if id := match[i]; id != 0 {
			if _, err := tx.Exec(`UPDATE pages SET project=?, folder=?, slug=?, question=?, content_md=?,
				keywords=?, text_bigram=?, revision=revision+1, updated_at=?, stale=0 WHERE id=?`,
				p.Project, p.Folder, slug, p.Question, truncateBytes(p.ContentMD, PageMaxBytes),
				p.Keywords, PageBigram(p), ts, id); err != nil {
				return added, updated, removed, fmt.Errorf("更新派生页 %q: %w", p.Question, err)
			}
			if _, err := tx.Exec(`DELETE FROM page_sessions WHERE page_id = ?`, id); err != nil {
				return added, updated, removed, err
			}
			if err := insertPageSessions(tx, id, p.Sessions); err != nil {
				return added, updated, removed, err
			}
			updated++
			continue
		}
		res, err := tx.Exec(`INSERT INTO pages(project, folder, slug, question, content_md, keywords,
			source, revision, pinned, updated_at, stale) VALUES (?,?,?,?,?,?,'cluster',1,0,?,0)`,
			p.Project, p.Folder, slug, p.Question, truncateBytes(p.ContentMD, PageMaxBytes), p.Keywords, ts)
		if err != nil {
			return added, updated, removed, fmt.Errorf("写入派生页 %q: %w", p.Question, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return added, updated, removed, err
		}
		if _, err := tx.Exec(`UPDATE pages SET text_bigram=? WHERE id=?`, PageBigram(p), id); err != nil {
			return added, updated, removed, err
		}
		if err := insertPageSessions(tx, id, p.Sessions); err != nil {
			return added, updated, removed, err
		}
		added++
	}
	return added, updated, removed, tx.Commit()
}

// itoaSmall 小整数转字符串（页 slug 后缀用，避免为一个数字引 strconv）。
func itoaSmall(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// insertPageSessions 批量挂成员（去重）。
func insertPageSessions(tx *sql.Tx, pageID int64, sids []string) error {
	seen := map[string]struct{}{}
	for _, sid := range sids {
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
