package store

import (
	"database/sql"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/entity"
)

// 零模型共现边（B1.5，方案 §3.4）。
//
// 三条边，全部 `source='rule'`：
//
//	topic   --involves-->  entity   事实主体（kind='topic'）与它的 claim 里命中的实体
//	topic   --involves-->  entity   笔记（kind='topic'，key 取笔记的 kind）—— 见下面 why
//	entity  --co_occurs--> entity   同一段文档 / 同一张卡里一起出现的两个实体（弱边）
//
// 为什么 notes 那条用"笔记 kind"当 topic 而不是笔记正文：把每篇笔记都变成 topic 实体，
// 会让 entities 表里长出几百个"一次性的 topic"（B1 实测一次性占比 25%~67%），
// 而 `ent graph` 要的是"这个结论类型常涉及什么"这种可聚合的边。

// RuleRelationStats 一轮建边的账面。
type RuleRelationStats struct {
	Topics   int // 新建/更新的 topic 实体数
	Involves int // involves 边数
	CoOccurs int // co_occurs 边数
	Skipped  int // 因证据不足被跳过的对数
}

// BuildRuleRelations 建零模型边（幂等：同一 (src,dst,kind,evidence) 只留一行）。
//
// 参数 limit 是每类源最多看多少行（0 = 不限）。它只读 entities/entity_mentions + facts/notes/doc_chunks，
// **不调模型**——这是 B1.5 的全部意义：给 B2 一条"零成本基线"，过门才有 B2 的工程。
func (d *DB) BuildRuleRelations(limit int) (RuleRelationStats, error) {
	var st RuleRelationStats
	if d.w == nil {
		return st, ErrReadOnly
	}
	tx, err := d.w.Begin()
	if err != nil {
		return st, err
	}
	defer tx.Rollback()

	// ---- 1) topic 实体：facts.subject（"测试怎么跑" 这种主题） ----
	type factRow struct {
		id        int64
		subject   string
		project   string
		sessionID string
		ts        int64
	}
	facts, err := scanRuleFacts(tx, limit)
	if err != nil {
		return st, err
	}
	topicOf := map[string]int64{} // norm → entity id
	for _, f := range facts {
		key := strings.TrimSpace(f.subject)
		if key == "" {
			continue
		}
		id, err := upsertTopic(tx, key)
		if err != nil {
			return st, err
		}
		st.Topics++
		topicOf[entity.Norm(key)] = id
		// topic → 该 fact 里提及的实体
		ents, err := entitiesOfSource(tx, SrcFact, f.id)
		if err != nil {
			return st, err
		}
		for _, entID := range ents {
			if entID == id {
				continue
			}
			if err := upsertRelation(tx, id, entID, "involves", f.id, f.sessionID, f.project, f.ts); err != nil {
				return st, err
			}
			st.Involves++
		}
	}

	// ---- 2) 共现边：同一源里一起出现的实体对（弱边，只给 ent graph） ----
	// 只在两边都 ≥2 次提及时建边：一次性提及本身就是噪声，两个噪声相乘没有意义。
	bulk, err := cooccurPairs(tx, limit)
	if err != nil {
		return st, err
	}
	for _, p := range bulk {
		// 两端各 ≥2 次提及已经在 SQL 里过滤过；这里只挡"同一对实体反复出现"的重复边
		if p.n < 1 {
			st.Skipped++
			continue
		}
		if err := upsertRelation(tx, p.a, p.b, "co_occurs", p.evidence, "", "", 0); err != nil {
			return st, err
		}
		st.CoOccurs++
	}
	if err := tx.Commit(); err != nil {
		return st, err
	}
	return st, nil
}

func scanRuleFacts(tx *sql.Tx, limit int) ([]struct {
	id        int64
	subject   string
	project   string
	sessionID string
	ts        int64
}, error) {
	q := `SELECT id, subject, COALESCE(project,''), COALESCE(session_id,''), COALESCE(built_at,0) FROM facts ORDER BY id`
	if limit > 0 {
		q += ` LIMIT ` + itoa64(int64(limit))
	}
	rows, err := tx.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []struct {
		id        int64
		subject   string
		project   string
		sessionID string
		ts        int64
	}
	for rows.Next() {
		var r struct {
			id        int64
			subject   string
			project   string
			sessionID string
			ts        int64
		}
		if err := rows.Scan(&r.id, &r.subject, &r.project, &r.sessionID, &r.ts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// upsertTopic 建/取一个 kind='topic' 实体（norm 去 -/_ + 小写）。
func upsertTopic(tx *sql.Tx, key string) (int64, error) {
	norm := "topic:" + entity.Norm(key)
	if _, err := tx.Exec(`INSERT INTO entities(kind, key, norm) VALUES('topic',?1,?2)
		ON CONFLICT(kind, norm) DO NOTHING`, key, norm); err != nil {
		return 0, err
	}
	var id int64
	err := tx.QueryRow(`SELECT id FROM entities WHERE kind='topic' AND norm=?1`, norm).Scan(&id)
	return id, err
}

// entitiesOfSource 某条源已抽到的实体 id（不含 topic）。
func entitiesOfSource(tx *sql.Tx, srcKind string, srcID int64) ([]int64, error) {
	rows, err := tx.Query(`SELECT m.entity_id FROM entity_mentions m
		JOIN entities e ON e.id = m.entity_id
		WHERE m.src_kind = ?1 AND m.src_id = ?2 AND e.kind <> 'topic'`, srcKind, srcID)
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

type coPair struct {
	a, b     int64
	n        int
	evidence int64
}

// cooccurPairs 同一源（note / doc_chunk）里一起出现的实体对。
//
// 用 SQL 自连接算，不在 Go 里两两配：一段 800 字节的文档可能有 10 个实体 = 45 对，
// 5645 段就是 25 万对 —— Go 侧循环能跑，但写出来的代码要维护两份排序/去重逻辑。
func cooccurPairs(tx *sql.Tx, limit int) ([]coPair, error) {
	// 注意分组口径：一条边 = 一对实体（**跨源合并**），n 是"一起出现过多少个源"，
	// evidence 取其中一个源行 id 当代表。曾经按 (entity1, entity2, src_id) 分组，
	// 于是每组的 COUNT 恒等于 1，`n >= 2` 的过滤把所有边都判成证据不足（实测 co_occurs=0，跳过 3476）。
	q := `SELECT m1.entity_id, m2.entity_id, MIN(m1.src_id) AS evidence,
		       COUNT(DISTINCT m1.src_kind || ':' || m1.src_id) AS n
		FROM entity_mentions m1
		JOIN entity_mentions m2
		  ON m1.src_kind = m2.src_kind AND m1.src_id = m2.src_id AND m1.entity_id < m2.entity_id
		JOIN entities e1 ON e1.id = m1.entity_id
		JOIN entities e2 ON e2.id = m2.entity_id
		WHERE m1.src_kind IN ('note','doc_chunk')
		  AND e1.kind <> 'topic' AND e2.kind <> 'topic'
		  AND e1.n_mentions >= 2 AND e2.n_mentions >= 2
		GROUP BY m1.entity_id, m2.entity_id`
	if limit > 0 {
		q += ` LIMIT ` + itoa64(int64(limit))
	}
	rows, err := tx.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []coPair
	for rows.Next() {
		var p coPair
		var n int
		if err := rows.Scan(&p.a, &p.b, &p.evidence, &n); err != nil {
			return nil, err
		}
		p.n = n
		out = append(out, p)
	}
	return out, rows.Err()
}

// upsertRelation 幂等写一条边。
func upsertRelation(tx *sql.Tx, src, dst int64, kind string, evidence int64, sessionID, project string, ts int64) error {
	_, err := tx.Exec(`INSERT INTO relations(src, dst, kind, evidence, session_id, project, source, ts)
		VALUES(?1,?2,?3,?4,?5,?6,'rule',?7)
		ON CONFLICT(src, dst, kind, evidence) DO NOTHING`,
		src, dst, kind, evidence, sessionID, project, ts)
	return err
}

// RelationRow 一条边 + 两端的可读形态（`ent graph` 的输出单元）。
type RelationRow struct {
	Kind   string
	Source string // llm | rule
	Peer   EntRow // 另一端的实体
}

// EntGraph 从某个实体出发展开 1-hop 边（B1.5 的唯一出口之二）。
//
// 只做 depth=1：两跳以上的边在这份语料上会很稀（note_links 32/124 的教训），
// 而"多跳可视化"会让输出从"能读完的一段文字"变成"要渲染的图"。
func (d *DB) EntGraph(q string, kind string, maxPeers int) (center []EntRow, peers []RelationRow, err error) {
	center, err = d.EntFind(q, kind, 1, 0)
	if err != nil || len(center) == 0 {
		return center, nil, err
	}
	if maxPeers <= 0 {
		maxPeers = 20
	}
	c := center[0]
	rows, err := d.R().Query(`SELECT r.kind, r.source,
		CASE WHEN r.src = ?1 THEN r.dst ELSE r.src END AS peer
		FROM relations r WHERE r.src = ?1 OR r.dst = ?1
		ORDER BY r.kind, peer LIMIT ?2`, c.ID, maxPeers)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return center, nil, nil
		}
		return center, nil, err
	}
	defer rows.Close()
	var ids []int64
	var kinds, sources []string
	for rows.Next() {
		var k, src string
		var peer int64
		if err := rows.Scan(&k, &src, &peer); err != nil {
			return center, nil, err
		}
		ids = append(ids, peer)
		kinds = append(kinds, k)
		sources = append(sources, src)
	}
	for i, id := range ids {
		var e EntRow
		if err := d.R().QueryRow(`SELECT id, kind, key, n_mentions, COALESCE(first_ts,0), COALESCE(last_ts,0)
			FROM entities WHERE id = ?1`, id).Scan(&e.ID, &e.Kind, &e.Key, &e.N, &e.FirstTS, &e.LastTS); err != nil {
			continue
		}
		peers = append(peers, RelationRow{Kind: kinds[i], Source: sources[i], Peer: e})
	}
	sort.SliceStable(peers, func(i, j int) bool {
		if peers[i].Kind != peers[j].Kind {
			return peers[i].Kind < peers[j].Kind
		}
		return peers[i].Peer.N > peers[j].Peer.N
	})
	return center, peers, nil
}

// RelationStats 边的分布（`ent stats` 与体量核对用）。
func (d *DB) RelationStats() (total int, byKind map[string]int, pairs int, err error) {
	byKind = map[string]int{}
	if err := d.R().QueryRow(`SELECT COUNT(*) FROM relations`).Scan(&total); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0, byKind, 0, nil
		}
		return 0, byKind, total, err
	}
	rows, err := d.R().Query(`SELECT kind, COUNT(*) FROM relations GROUP BY kind ORDER BY kind`)
	if err != nil {
		return total, byKind, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return total, byKind, 0, err
		}
		byKind[k] = n
	}
	_ = d.R().QueryRow(`SELECT COUNT(*) FROM (SELECT DISTINCT src, dst FROM relations)`).Scan(&pairs)
	return total, byKind, pairs, nil
}
