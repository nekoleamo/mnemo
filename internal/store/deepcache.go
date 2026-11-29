package store

import (
	"encoding/json"
	"sort"
	"strings"
)

// DeepCacheEntry 一次深挖重排的缓存条目。
//
// 键是 (QHash, CandHash)：**候选集一变就自动失效**。库增量索引后候选会变，
// 旧排名对新候选不成立 —— 这比"定时清缓存"可靠（不用想"什么时候该清"）。
type DeepCacheEntry struct {
	QHash    string   `json:"qhash"`
	CandHash string   `json:"cand_hash"`
	QNorm    string   `json:"q_norm,omitempty"`
	Ranked   []string `json:"ranked"` // 重排后的 session_id 顺序
	Model    string   `json:"model,omitempty"`
	BuiltAt  int64    `json:"built_at"`
}

// PutDeepCache 写一条缓存（同键覆盖）。
func (d *DB) PutDeepCache(e DeepCacheEntry) error {
	if d.w == nil {
		return ErrReadOnly
	}
	b, err := json.Marshal(e.Ranked)
	if err != nil {
		return err
	}
	at := e.BuiltAt
	if at == 0 {
		at = NowMS()
	}
	_, err = d.w.Exec(`INSERT INTO deep_cache(qhash, cand_hash, q_norm, ranked, model, built_at)
		VALUES(?1,?2,?3,?4,?5,?6)
		ON CONFLICT(qhash, cand_hash) DO UPDATE SET
			q_norm=excluded.q_norm, ranked=excluded.ranked, model=excluded.model, built_at=excluded.built_at`,
		e.QHash, e.CandHash, e.QNorm, string(b), e.Model, at)
	return err
}

// GetDeepCache 取一条缓存；键任一不匹配都算 miss（返回 ok=false）。
func (d *DB) GetDeepCache(qhash, candHash string) (DeepCacheEntry, bool, error) {
	var e DeepCacheEntry
	var ranked string
	err := d.R().QueryRow(`SELECT qhash, cand_hash, q_norm, ranked, model, built_at
		FROM deep_cache WHERE qhash = ?1 AND cand_hash = ?2`, qhash, candHash).
		Scan(&e.QHash, &e.CandHash, &e.QNorm, &ranked, &e.Model, &e.BuiltAt)
	if err != nil {
		if strings.Contains(err.Error(), "no rows") {
			return DeepCacheEntry{}, false, nil
		}
		return DeepCacheEntry{}, false, err
	}
	if json.Unmarshal([]byte(ranked), &e.Ranked) != nil {
		return DeepCacheEntry{}, false, nil // 坏行当 miss：缓存不值得为它报错
	}
	return e, len(e.Ranked) > 0, nil
}

// PruneDeepCache 删掉 built_at 早于 before 的条目（毫秒时间戳）。返回删了几条。
//
// 为什么按龄删而不是按条数：条目数天然有上限（高频查询就那么多），
// 真正的垃圾是"几周前对旧候选集的排名"。
func (d *DB) PruneDeepCache(before int64) (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	res, err := d.w.Exec(`DELETE FROM deep_cache WHERE built_at < ?1`, before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeepCacheStats 缓存条数与最近构建时间。
func (d *DB) DeepCacheStats() (n int, lastAt int64, err error) {
	err = d.R().QueryRow(`SELECT COUNT(*), COALESCE(MAX(built_at),0) FROM deep_cache`).Scan(&n, &lastAt)
	return n, lastAt, err
}

// CacheKey 缓存键用的归一化：`Normalize` 之后再压空白。
//
// 为什么不直接用 Normalize：它不压连续空白，而"沙箱  构建"与"沙箱 构建"是同一个查询 ——
// 不合并会让缓存命中率凭空掉一半（实测：3 条同义查询被分成 2 组）。
// deep 包的 QHash 也调它，保证"聚合"与"查缓存"用同一把尺子。
func CacheKey(q string) string {
	return strings.Join(strings.Fields(Normalize(q)), " ")
}

// QueryFreq 一条被反复问的查询。
type QueryFreq struct {
	Q       string // 最近一次的原文（归一化后相同就归为同一条）
	N       int    // 出现次数
	ResultN int    // 最近一次的命中会话数（0 = 上次是零命中）
	LastAt  int64
}

// FrequentQueries 从 query_log 里聚合"被反复问"的查询（次数 ≥ minHits）。
//
// 为什么要 Go 侧聚合：`query_log.q` 存的是原文，同一句话的空白/大小写不同会分到两组，
// 而"归一化后相同"才是同一个查询（与召回侧的归一化同一套：store.Normalize）。
//
// 只读、零模型：调用方（`mnemo deep cache`）拿它当"值得离线深挖哪些查询"的输入。
func (d *DB) FrequentQueries(minHits, limit int, since int64) ([]QueryFreq, error) {
	if minHits < 1 {
		minHits = 1
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.R().Query(`SELECT COALESCE(q,''), COALESCE(result_n,0), ts FROM query_log
		WHERE COALESCE(q,'') <> '' AND ts >= ?1 AND mode NOT IN ('doc','ent') ORDER BY ts DESC`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	agg := map[string]*QueryFreq{}
	for rows.Next() {
		var q string
		var resultN int
		var ts int64
		if err := rows.Scan(&q, &resultN, &ts); err != nil {
			return nil, err
		}
		key := CacheKey(q)
		if key == "" {
			continue
		}
		if f, ok := agg[key]; ok {
			f.N++
			continue
		}
		agg[key] = &QueryFreq{Q: q, N: 1, ResultN: resultN, LastAt: ts}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]QueryFreq, 0, len(agg))
	for _, f := range agg {
		if f.N >= minHits {
			out = append(out, *f)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].N != out[b].N {
			return out[a].N > out[b].N
		}
		return out[a].LastAt > out[b].LastAt
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
