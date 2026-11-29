package store

import (
	"database/sql"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/entity"
)

// 实体层（B1）：把 notes / facts / cards / doc_chunks 里的实体抽成 entities + entity_mentions。
//
// v2（2026-11-29）：抽取器多了 `version` / `config` / `component` 三类，其中 component 需要一份
// **组件词表**——词表从本库自己长出来的 project 名（sessions/facts/notes/cards 的 project 列）里取，
// 所以换机器、换项目自动适配，不硬编码作者的项目。
//
// 为什么把 **cards** 也算一类源（2026-11-29 加，B2 的前置）：B2 的素材就是"一个会话的卡"，
// 而它的两条硬规矩是"两端必须是本会话提到过的实体"。只从 notes/facts 抽的话，
// 真库里 424 个有卡的会话只有 79 个能凑出 ≥2 个实体（一条事实平均只带 1 个）——
// 关系层会在"素材不足"上卡死，而这不是模型的问题。卡的标题/摘要/关键词正是"这个会话在讲什么"，
// 抽它就等于给每个会话一份自己的实体清单。
//
// 三条设计约束（方案 §3.3 / §4.4）：
//  1. **派生数据**：不进 `sync`、不进 `export --md`，对端自己重建；
//  2. **幂等**：同一条源重复抽不产生重复行（主键 (src_kind, src_id, entity_id)）；
//  3. **按水位增量**：maintain 每轮只处理 id 大于水位的行，成本随新增量走。

// 水位 meta 键（按源表分开：notes 有更新语义，facts/doc_chunks 主要是新增）。
const (
	entWMNote = "ent_wm_note"
	entWMFact = "ent_wm_fact"
	entWMDoc  = "ent_wm_doc"
	entWMCard = "ent_wm_card"
)

// EntExtractStats 一轮抽取的账面。
type EntExtractStats struct {
	Notes, Facts, Cards, DocChunks int // 处理过的源行数
	Mentions                       int // 写进去的提及数
	Entities                       int // 涉及的去重实体数
}

// SourceKind 提及来源（与 entity_mentions.src_kind 一一对应）。
const (
	SrcNote     = "note"
	SrcFact     = "fact"
	SrcDocChunk = "doc_chunk"
	SrcCard     = "card"
)

// ResetEntities 清空实体层并把水位归零（抽完规则改过时用）。
//
// 为什么需要：抽取器是**派生数据**，规则一改，旧结果就是错的；而增量水位会让
// 已经处理过的行永远不再重抽（"功能改了、结果没变"的经典坑，A1 的 doc index 也踩过同款）。
func (d *DB) ResetEntities() error {
	if d.w == nil {
		return ErrReadOnly
	}
	tx, err := d.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM entity_mentions`,
		`DELETE FROM entities`,
		// 每个源都要清 —— 漏一个的表现是"重建之后那类源 0 行"，而且不报错
		// （2026-11-29 实踩：加了 cards 源却忘了这里，重建后卡片提及从 2248 条变 0）。
		`DELETE FROM meta WHERE key IN ('` + entWMNote + `','` + entWMFact + `','` +
			entWMCard + `','` + entWMDoc + `')`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ExtractEntities 增量抽实体提及（maintain 顺手跑；也可 `mnemo ent build` 手动跑）。
//
// limit 是**每类**源最多处理多少行（0 = 不限）：maintain 里给小值，避免一轮吃掉几秒。
func (d *DB) ExtractEntities(batch int) (EntExtractStats, error) {
	var st EntExtractStats
	if d.w == nil {
		return st, ErrReadOnly
	}
	type src struct {
		kind, metaKey string
		load          func(wm int64, limit int) ([]entSrcRow, error)
	}
	srcs := []src{
		{SrcNote, entWMNote, d.entNoteRows},
		{SrcFact, entWMFact, d.entFactRows},
		{SrcCard, entWMCard, d.entCardRows},
		{SrcDocChunk, entWMDoc, d.entDocRows},
	}
	for _, s := range srcs {
		wm := int64(0)
		if v, err := d.MetaGet(s.metaKey); err == nil && v != "" {
			wm, _ = strconv.ParseInt(v, 10, 64)
		}
		rows, err := s.load(wm, batch)
		if err != nil {
			return st, err
		}
		if len(rows) == 0 {
			continue
		}
		// 一个事务处理这一批：中途失败不留"抽了一半"的水位
		tx, err := d.w.Begin()
		if err != nil {
			return st, err
		}
		maxID := wm
		vocab := d.entComponentVocab()
		for _, r := range rows {
			mentions := entity.ExtractWith(r.text, vocab)
			if err := entReplaceMentions(tx, s.kind, r, mentions); err != nil {
				tx.Rollback()
				return st, err
			}
			st.Mentions += len(mentions)
			if r.id > maxID {
				maxID = r.id
			}
		}
		if _, err := tx.Exec(`INSERT INTO meta(key,value) VALUES(?1,?2)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`, s.metaKey, itoa64(maxID)); err != nil {
			tx.Rollback()
			return st, err
		}
		if err := tx.Commit(); err != nil {
			return st, err
		}
		switch s.kind {
		case SrcNote:
			st.Notes = len(rows)
		case SrcFact:
			st.Facts = len(rows)
		case SrcCard:
			st.Cards = len(rows)
		default:
			st.DocChunks = len(rows)
		}
	}
	// 计数与时间窗回写：只算"今天动过的那批"，否则每次都要全表重算
	if err := d.refreshEntityCounts(); err != nil {
		return st, err
	}
	_ = d.R().QueryRow(`SELECT COUNT(*) FROM entities`).Scan(&st.Entities)
	return st, nil
}

// entSrcRow 一条待抽的源。
type entSrcRow struct {
	id        int64
	text      string
	project   string
	sessionID string
	ts        int64
}

func (d *DB) entNoteRows(wm int64, limit int) ([]entSrcRow, error) {
	q := `SELECT id, text, project, COALESCE(source_session,''), updated_at FROM notes WHERE id > ?1 ORDER BY id`
	if limit > 0 {
		q += ` LIMIT ` + itoa64(int64(limit))
	}
	return d.scanEntRows(q, wm)
}

func (d *DB) entFactRows(wm int64, limit int) ([]entSrcRow, error) {
	// subject + claim 一起抽：主体里也常有实体（"18201 端口是 reranker"）
	q := `SELECT id, subject || ' ' || claim, project, COALESCE(session_id,''), built_at FROM facts WHERE id > ?1 ORDER BY id`
	if limit > 0 {
		q += ` LIMIT ` + itoa64(int64(limit))
	}
	return d.scanEntRows(q, wm)
}

func (d *DB) entCardRows(wm int64, limit int) ([]entSrcRow, error) {
	// 标题 + 摘要 + 关键词：这三段是"这个会话在讲什么"的最小充分材料（正文 text 更大但更吵）
	q := `SELECT id, title || ' ' || digest || ' ' || keywords, project, session_id, built_at
		FROM cards WHERE id > ?1 ORDER BY id`
	if limit > 0 {
		q += ` LIMIT ` + itoa64(int64(limit))
	}
	return d.scanEntRows(q, wm)
}

func (d *DB) entDocRows(wm int64, limit int) ([]entSrcRow, error) {
	q := `SELECT id, text, '', '', built_at FROM doc_chunks WHERE id > ?1 ORDER BY id`
	if limit > 0 {
		q += ` LIMIT ` + itoa64(int64(limit))
	}
	return d.scanEntRows(q, wm)
}

func (d *DB) scanEntRows(q string, wm int64) ([]entSrcRow, error) {
	rows, err := d.R().Query(q, wm)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil // v14 之前的老库
		}
		return nil, err
	}
	defer rows.Close()
	var out []entSrcRow
	for rows.Next() {
		var r entSrcRow
		if err := rows.Scan(&r.id, &r.text, &r.project, &r.sessionID, &r.ts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// entComponentVocab 组件词表：本库里**真正是项目名**的那些值。
//
// 三条过滤（都是真库上撞出来的，见 §111.8）：
//  1. **至少 3 条会话**才算项目 —— 一次性的 project 值（`foo-proj`、`test-proj`）是手误/试验；
//  2. 通用词不进词表（`notes`/`agent`/`harness`/`tools`/`docs`…）：它们在代码与文档里作为普通单词
//     出现得比作为项目名多得多 —— 实测 `notes` 一条就贡献 265 次提及，全是 `notes.go` 这种误配；
//  3. 长度 ≥4（`ui`/`api` 这类两三个字母的词命中太多，不构成"组件"）。
//
// 词表本身来自库，不硬编码作者的项目；换机器/换项目自动跟着变。
func (d *DB) entComponentVocab() []string {
	skip := map[string]bool{
		"notes": true, "note": true, "agent": true, "agents": true, "harness": true,
		"tools": true, "tool": true, "docs": true, "doc": true, "tests": true, "test": true,
		"ui": true, "web": true, "api": true, "cli": true, "app": true, "apps": true,
		"tmp": true, "local": true, "artifacts": true, "subagent": true, "plugin": true,
		"plugins": true, "extensions": true, "scripts": true, "config": true, "*": true,
	}
	rows, err := d.R().Query(`SELECT project, COUNT(*) n FROM sessions
		WHERE COALESCE(project,'') <> '' AND project <> '*'
		GROUP BY project HAVING n >= 3
		UNION
		SELECT project, COUNT(*) n FROM facts
		WHERE COALESCE(project,'') <> '' AND project <> '*'
		GROUP BY project HAVING n >= 3
		ORDER BY project`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []string
	for rows.Next() {
		var p string
		var n int
		if err := rows.Scan(&p, &n); err != nil {
			return out
		}
		p = strings.TrimSpace(p)
		low := strings.ToLower(p)
		if skip[low] || len([]rune(p)) < 4 || seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, p)
	}
	return out
}

// entReplaceMentions 用新的提及集合替换一条源的全部提及（删旧插新 = 天然幂等）。
func entReplaceMentions(tx *sql.Tx, srcKind string, r entSrcRow, mentions []entity.Mention) error {
	if _, err := tx.Exec(`DELETE FROM entity_mentions WHERE src_kind = ?1 AND src_id = ?2`, srcKind, r.id); err != nil {
		return err
	}
	for _, m := range mentions {
		var entID int64
		// upsert：UNIQUE(kind, norm) 是去重键；key 保留**第一次**出现的形态（人读的那个）
		if _, err := tx.Exec(`INSERT INTO entities(kind, key, norm) VALUES(?1,?2,?3)
			ON CONFLICT(kind, norm) DO NOTHING`, m.Kind, m.Key, m.Norm); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT id FROM entities WHERE kind = ?1 AND norm = ?2`, m.Kind, m.Norm).Scan(&entID); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO entity_mentions(entity_id, src_kind, src_id, project, session_id, ts, snippet)
			VALUES(?1,?2,?3,NULLIF(?4,''),NULLIF(?5,''),?6,?7)
			ON CONFLICT(src_kind, src_id, entity_id) DO UPDATE SET snippet=excluded.snippet`,
			entID, srcKind, r.id, r.project, r.sessionID, r.ts, m.Snippet); err != nil {
			return err
		}
	}
	return nil
}

// refreshEntityCounts 回写 n_mentions / first_ts / last_ts。
//
// 只更新"计数与事实不一致"的行（子查询比对）：全量重算在大库上是 4 万行扫描，
// 而这一步每轮维护都会跑。
func (d *DB) refreshEntityCounts() error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`UPDATE entities SET
		n_mentions = (SELECT COUNT(*) FROM entity_mentions m WHERE m.entity_id = entities.id),
		first_ts   = (SELECT MIN(ts) FROM entity_mentions m WHERE m.entity_id = entities.id),
		last_ts    = (SELECT MAX(ts) FROM entity_mentions m WHERE m.entity_id = entities.id)
		WHERE n_mentions <> (SELECT COUNT(*) FROM entity_mentions m WHERE m.entity_id = entities.id)`)
	return err
}

// EntRow 一个实体 + 它的提及（`ent find` 的输出单元）。
type EntRow struct {
	ID       int64
	Kind     string
	Key      string
	N        int
	FirstTS  int64
	LastTS   int64
	Mentions []EntMention
}

// EntMention 一条提及（带可点回去的引用）。
type EntMention struct {
	SrcKind   string
	SrcID     int64
	Ref       string // note:12 / fact:7 / doc:docs/x.md:10-20
	Project   string
	SessionID string
	TS        int64
	Snippet   string
}

// EntFind 按字面量/归一化键模糊找实体，按 kind 分组（CLI 负责渲染分组）。
//
// 匹配口径：norm 包含查询的 norm，或 key 不区分大小写包含原串。
// 为什么用"包含"而不是前缀：用户常记得名字的一部分（`VECTOR_TIMEOUT` 之于 MNEMO_VECTOR_TIMEOUT_MS）。
func (d *DB) EntFind(q string, kind string, limit int, withMentions int) ([]EntRow, error) {
	if limit <= 0 {
		limit = 20
	}
	if withMentions <= 0 {
		withMentions = 3
	}
	nq := entity.Norm(q)
	if nq == "" && q == "" {
		return nil, nil
	}
	sqlQ := `SELECT id, kind, key, n_mentions, COALESCE(first_ts,0), COALESCE(last_ts,0)
		FROM entities WHERE (norm LIKE ?1 OR lower(key) LIKE ?2)`
	args := []any{"%" + nq + "%", "%" + strings.ToLower(q) + "%"}
	if kind != "" {
		sqlQ += ` AND kind = ?3`
		args = append(args, kind)
	}
	sqlQ += ` ORDER BY n_mentions DESC, last_ts DESC LIMIT ` + itoa64(int64(limit))
	rows, err := d.R().Query(sqlQ, args...)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []EntRow
	for rows.Next() {
		var r EntRow
		if err := rows.Scan(&r.ID, &r.Kind, &r.Key, &r.N, &r.FirstTS, &r.LastTS); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		ms, err := d.entMentions(out[i].ID, withMentions)
		if err != nil {
			return nil, err
		}
		out[i].Mentions = ms
	}
	return out, nil
}

// entMentions 取某实体的最近 N 条提及，并把 src 变成可点回去的引用串。
func (d *DB) entMentions(entID int64, limit int) ([]EntMention, error) {
	rows, err := d.R().Query(`SELECT m.src_kind, m.src_id, COALESCE(m.project,''), COALESCE(m.session_id,''),
		COALESCE(m.ts,0), COALESCE(m.snippet,''),
		COALESCE((SELECT d.rel FROM doc_chunks c JOIN docs d ON d.id = c.doc_id WHERE m.src_kind='doc_chunk' AND c.id = m.src_id), ''),
		COALESCE((SELECT c.line_from FROM doc_chunks c WHERE m.src_kind='doc_chunk' AND c.id = m.src_id), 0),
		COALESCE((SELECT c.line_to FROM doc_chunks c WHERE m.src_kind='doc_chunk' AND c.id = m.src_id), 0)
		FROM entity_mentions m WHERE m.entity_id = ?1 ORDER BY m.ts DESC LIMIT ?2`, entID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EntMention
	for rows.Next() {
		var m EntMention
		var rel string
		var from, to int
		if err := rows.Scan(&m.SrcKind, &m.SrcID, &m.Project, &m.SessionID, &m.TS, &m.Snippet, &rel, &from, &to); err != nil {
			return nil, err
		}
		switch m.SrcKind {
		case SrcNote:
			m.Ref = "note:" + itoa64(m.SrcID)
		case SrcFact:
			m.Ref = "fact:" + itoa64(m.SrcID)
		case SrcCard:
			m.Ref = "card:" + itoa64(m.SrcID)
		case SrcDocChunk:
			if rel != "" {
				m.Ref = "doc:" + rel + ":" + itoa64(int64(from)) + "-" + itoa64(int64(to))
			} else {
				m.Ref = "doc_chunk:" + itoa64(m.SrcID)
			}
		default:
			m.Ref = m.SrcKind + ":" + itoa64(m.SrcID)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// EntList 列一类实体（按提及次数降序）。
//
// 单独一个函数而不是给 EntFind 加参数：`ent ls --kind port` 是"这类里都有什么"，
// 不涉及模糊匹配 —— 两者混在一个入口里，迟早出现"查端口时顺手带上了模糊匹配"的怪结果。
func (d *DB) EntList(kind string, limit, minN int) ([]EntRow, error) {
	if limit <= 0 {
		limit = 20
	}
	if minN <= 0 {
		minN = 1
	}
	rows, err := d.R().Query(`SELECT id, kind, key, n_mentions, COALESCE(first_ts,0), COALESCE(last_ts,0)
		FROM entities WHERE kind = ?1 AND n_mentions >= ?2
		ORDER BY n_mentions DESC, last_ts DESC LIMIT ?3`, kind, minN, limit)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []EntRow
	for rows.Next() {
		var r EntRow
		if err := rows.Scan(&r.ID, &r.Kind, &r.Key, &r.N, &r.FirstTS, &r.LastTS); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// EntKindCount 一类实体的条数与其提及总数。
type EntKindCount struct {
	Kind     string
	Entities int
	Mentions int
}

// EntStats 实体层账目（`ent stats` 与 doctor 用）。
func (d *DB) EntStats() (total, mentions int, byKind []EntKindCount, err error) {
	if err := d.R().QueryRow(`SELECT COUNT(*) FROM entities`).Scan(&total); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0, 0, nil, nil
		}
		return 0, 0, nil, err
	}
	if err := d.R().QueryRow(`SELECT COUNT(*) FROM entity_mentions`).Scan(&mentions); err != nil {
		return total, 0, nil, err
	}
	for _, k := range entity.Kinds {
		var ec, mc int
		if err := d.R().QueryRow(`SELECT COUNT(*), COALESCE(SUM(n_mentions),0) FROM entities WHERE kind = ?1`, k).
			Scan(&ec, &mc); err != nil {
			return total, mentions, byKind, err
		}
		byKind = append(byKind, EntKindCount{Kind: k, Entities: ec, Mentions: mc})
	}
	return total, mentions, byKind, nil
}

// EntWatermarks 各源已抽到的 id 水位（`ent stats` 显示"未抽多少"用）。
func (d *DB) EntWatermarks() map[string]int64 {
	out := map[string]int64{}
	for _, k := range []string{entWMNote, entWMFact, entWMCard, entWMDoc} {
		if v, err := d.MetaGet(k); err == nil && v != "" {
			out[k], _ = strconv.ParseInt(v, 10, 64)
		}
	}
	return out
}

// EntBacklog 每类源还有多少行没抽（id 大于水位数）。
func (d *DB) EntBacklog() (notes, facts, cards, docChunks int, err error) {
	wm := d.EntWatermarks()
	count := func(table, key string) int {
		var n int
		q := `SELECT COUNT(*) FROM ` + table + ` WHERE id > ?1`
		if e := d.R().QueryRow(q, wm[key]).Scan(&n); e != nil {
			return 0
		}
		return n
	}
	return count("notes", entWMNote), count("facts", entWMFact), count("cards", entWMCard),
		count("doc_chunks", entWMDoc), nil
}

// itoa64 小工具（避免为两处整数转换 import strconv 两次）。
func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
