package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
)

// 外部文档层。
//
// 与"会话记忆"的分工：doc 是**外部资料**（仓库里的 md/go/配置文件），
// note 是**结论**（我们定过什么），page 是**一段过程**（这件事怎么发生的）。
// 三者边界不能糊：同一句话不该同时出现在两处。

// Doc 一个被索引的文件。
type Doc struct {
	ID        int64  `json:"id"`
	Root      string `json:"root"`
	Rel       string `json:"rel"`
	Lang      string `json:"lang"`
	Bytes     int    `json:"bytes"`
	MTime     int64  `json:"mtime"`
	UpdatedAt int64  `json:"updated_at"`
	Chunks    int    `json:"chunks,omitempty"`
}

// DocChunk 一个文档段（带行号，回答"在第几行"）。
type DocChunk struct {
	ID       int64
	DocID    int64
	LineFrom int
	LineTo   int
	Text     string
	Bigram   string // 索引时算好的 bigram（打分直接用，别在查询路径上重算）
	// Heading 这一段所属的标题链面包屑（原始形态，如 "二、方案 › 2.1 维护做什么"）。
	//
	// 落库时转成 bigram 形态（与 text_bigram 同一套切词）—— unicode61 把连续汉字
	// 当一个 token，不预切就搜不到；而这一列的存在意义就是给 FTS 当独立加权列。
	Heading string
}

// DocRoots 读"自动索引的文档目录"配置（meta.doc_roots，JSON 数组）。
//
// 为什么要持久化这份清单：`mnemo doc index` 是一次性动作，而文档会持续改；
// 用户不该记着"每周手动跑一次"。登记过的目录由 `mnemo maintain` 顺手增量索引，
// 所以"默认开启"才是有意义的 —— 否则 tail 模式永远是空的（库里没文档）。
func (d *DB) DocRoots() ([]string, error) {
	v, err := d.MetaGet("doc_roots")
	if err != nil || v == "" {
		return nil, err
	}
	var roots []string
	if err := json.Unmarshal([]byte(v), &roots); err != nil {
		return nil, nil // 配置坏了就当没配，不影响主流程
	}
	return roots, nil
}

// SetDocRoots 写回配置（去重 + 去空）。
func (d *DB) SetDocRoots(roots []string) error {
	seen := map[string]struct{}{}
	var out []string
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	blob, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return d.MetaSet("doc_roots", string(blob))
}

// DocStat 索引统计（`mnemo doc stats`）。
type DocStat struct {
	Docs      int
	Chunks    int
	Bytes     int64
	Roots     []string
	UpdatedAt int64
}

// DocFileState 现有索引里某文件的状态（增量判定用）。
func (d *DB) DocFileState(root, rel string) (id int64, mtime int64, size int, ok bool, err error) {
	err = d.r[0].QueryRow(`SELECT id, mtime, bytes FROM docs WHERE root = ? AND rel = ?`, root, rel).
		Scan(&id, &mtime, &size)
	if err == sql.ErrNoRows {
		return 0, 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, 0, false, err
	}
	return id, mtime, size, true, nil
}

// ReplaceDoc 用新的分段结果替换一个文件的索引（先删旧段再插新段）。
//
// 为什么整份替换而不是按行 diff：文件改一处，行号全变；按行 diff 会让"在第几行"错位，
// 而"在哪一行"正是文档段最有用的信息。
func (d *DB) ReplaceDoc(doc Doc, chunks []DocChunk) (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	tx, err := d.w.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`SELECT id FROM docs WHERE root = ? AND rel = ?`, doc.Root, doc.Rel).Scan(&id)
	switch {
	case err == sql.ErrNoRows:
		res, ierr := tx.Exec(`INSERT INTO docs(root, rel, lang, bytes, mtime, updated_at) VALUES (?,?,?,?,?,?)`,
			doc.Root, doc.Rel, doc.Lang, doc.Bytes, doc.MTime, nowMS())
		if ierr != nil {
			return 0, ierr
		}
		if id, err = res.LastInsertId(); err != nil {
			return 0, err
		}
	case err != nil:
		return 0, err
	default:
		if _, err := tx.Exec(`UPDATE docs SET lang=?, bytes=?, mtime=?, updated_at=? WHERE id=?`,
			doc.Lang, doc.Bytes, doc.MTime, nowMS(), id); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM doc_chunks WHERE doc_id = ?`, id); err != nil {
			return 0, err
		}
	}
	ts := nowMS()
	// text_rel 存相对路径的 bigram 形态：A1 的"按文件名问"靠这一列。
	// 为什么不是原样存：FTS 用 unicode61，连续汉字是一个 token，`环境变量` 搜不到 `docs/环境变量.md`
	// 里的 `环境变量`（它被切成整段一个 token）；bigram 预切后 `环境` 才能命中。
	relBigram := Bigrams(Normalize(doc.Rel))
	for _, c := range chunks {
		if _, err := tx.Exec(`INSERT INTO doc_chunks(doc_id, line_from, line_to, text, text_bigram, heading, text_rel, built_at)
			VALUES (?,?,?,?,?,?,?,?)`, id, c.LineFrom, c.LineTo, c.Text, Bigrams(Normalize(c.Text)),
			Bigrams(Normalize(c.Heading)), relBigram, ts); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// DeleteDoc 删一个文件的索引（文件已不存在时用）。
func (d *DB) DeleteDoc(root, rel string) (bool, error) {
	if d.w == nil {
		return false, ErrReadOnly
	}
	var id int64
	err := d.r[0].QueryRow(`SELECT id FROM docs WHERE root = ? AND rel = ?`, root, rel).Scan(&id)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	tx, err := d.w.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM doc_chunks WHERE doc_id = ?`, id); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM docs WHERE id = ?`, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// DeleteDocRoot 摘掉一整棵树。
func (d *DB) DeleteDocRoot(root string) (docs, chunks int, err error) {
	if d.w == nil {
		return 0, 0, ErrReadOnly
	}
	tx, err := d.w.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	if err := tx.QueryRow(`SELECT COUNT(*) FROM doc_chunks WHERE doc_id IN (SELECT id FROM docs WHERE root = ?)`,
		root).Scan(&chunks); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM docs WHERE root = ?`, root).Scan(&docs); err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(`DELETE FROM doc_chunks WHERE doc_id IN (SELECT id FROM docs WHERE root = ?)`, root); err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(`DELETE FROM docs WHERE root = ?`, root); err != nil {
		return 0, 0, err
	}
	return docs, chunks, tx.Commit()
}

// ListDocs 列出索引里的文件（root 空 = 全部）。
func (d *DB) ListDocs(root string, limit int) ([]Doc, error) {
	if limit <= 0 {
		limit = 200
	}
	q := `SELECT d.id, d.root, d.rel, d.lang, d.bytes, d.mtime, d.updated_at,
	        (SELECT COUNT(*) FROM doc_chunks c WHERE c.doc_id = d.id)
	      FROM docs d`
	var args []any
	if root != "" {
		q += ` WHERE d.root = ?`
		args = append(args, root)
	}
	q += ` ORDER BY d.root, d.rel LIMIT ?`
	args = append(args, limit)
	rows, err := d.r[0].Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Doc
	for rows.Next() {
		var doc Doc
		if err := rows.Scan(&doc.ID, &doc.Root, &doc.Rel, &doc.Lang, &doc.Bytes, &doc.MTime,
			&doc.UpdatedAt, &doc.Chunks); err != nil {
			return nil, err
		}
		out = append(out, doc)
	}
	return out, rows.Err()
}

// DocStats 索引统计。
func (d *DB) DocStats() (DocStat, error) {
	var s DocStat
	if err := d.r[0].QueryRow(`SELECT COUNT(*), COALESCE(SUM(bytes),0), COALESCE(MAX(updated_at),0) FROM docs`).
		Scan(&s.Docs, &s.Bytes, &s.UpdatedAt); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return s, nil // v12 之前的老库：当没建
		}
		return s, err
	}
	if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM doc_chunks`).Scan(&s.Chunks); err != nil {
		return s, err
	}
	rows, err := d.r[0].Query(`SELECT DISTINCT root FROM docs ORDER BY root`)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return s, err
		}
		s.Roots = append(s.Roots, r)
	}
	return s, rows.Err()
}

// DocRootCounts 某个根目录的文件数与段数（GUI 的文档页按根目录分组显示）。
func (d *DB) DocRootCounts(root string) (docs, chunks int, err error) {
	if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM docs WHERE root = ?`, root).Scan(&docs); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0, 0, nil // v12 之前的老库：当没建（与 DocStats 同一口径）
		}
		return 0, 0, err
	}
	if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM doc_chunks WHERE doc_id IN (SELECT id FROM docs WHERE root = ?)`,
		root).Scan(&chunks); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return docs, 0, nil
		}
		return 0, 0, err
	}
	return docs, chunks, nil
}

// DocChunksByIDs 批量取段（召回打分的 Go 侧要用），并带上文件信息。
func (d *DB) DocChunksByIDs(ids []int64) (map[int64]DocChunk, map[int64]Doc, error) {
	chunks := map[int64]DocChunk{}
	docs := map[int64]Doc{}
	if len(ids) == 0 {
		return chunks, docs, nil
	}
	rows, err := d.r[0].Query(`SELECT id, doc_id, line_from, line_to, text, COALESCE(text_bigram,'')
		FROM doc_chunks WHERE id IN (`+placeholdersN(len(ids))+`)`, anySlice(ids)...)
	if err != nil {
		return nil, nil, err
	}
	var docIDs []int64
	seen := map[int64]struct{}{}
	for rows.Next() {
		var c DocChunk
		if err := rows.Scan(&c.ID, &c.DocID, &c.LineFrom, &c.LineTo, &c.Text, &c.Bigram); err != nil {
			rows.Close()
			return nil, nil, err
		}
		chunks[c.ID] = c
		if _, dup := seen[c.DocID]; !dup {
			seen[c.DocID] = struct{}{}
			docIDs = append(docIDs, c.DocID)
		}
	}
	rows.Close()
	if len(docIDs) == 0 {
		return chunks, docs, nil
	}
	dr, err := d.r[0].Query(`SELECT id, root, rel, lang, bytes, mtime, updated_at FROM docs
		WHERE id IN (`+placeholdersN(len(docIDs))+`)`, anySlice(docIDs)...)
	if err != nil {
		return nil, nil, err
	}
	defer dr.Close()
	for dr.Next() {
		var doc Doc
		if err := dr.Scan(&doc.ID, &doc.Root, &doc.Rel, &doc.Lang, &doc.Bytes, &doc.MTime, &doc.UpdatedAt); err != nil {
			return nil, nil, err
		}
		docs[doc.ID] = doc
	}
	return chunks, docs, dr.Err()
}

// DocPath 拼出完整路径（渲染用）。
func (c DocChunk) String(doc Doc) string {
	return fmt.Sprintf("%s:%d-%d", filepath.ToSlash(doc.Rel), c.LineFrom, c.LineTo)
}
