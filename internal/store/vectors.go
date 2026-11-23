package store

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/vecmath"
)

// pro 档向量层的读写（session_vectors 表，见 schema_v5/v6.sql）。
//
// v6 起一个会话有**多段**向量（title / ask / answer）：单条画像向量会把长会话"平均"掉，
// 召回侧对同一会话的多段取最大余弦（max-pool）——相当于用"最像的那一段"代表会话。

// VectorRow 一段会话向量。
type VectorRow struct {
	SessionID string
	Seg       string
	Vec       []float32
}

// VectorSet 整库向量的内存表示（一段一行）。
type VectorSet struct {
	K    int
	IDs  []string  // 与 Vecs 按行对齐（同一会话可能出现多次）
	Segs []string  //
	Vecs []float32 // 行优先扁平
}

// N 行数（段数，不是会话数）。
func (s *VectorSet) N() int { return len(s.IDs) }

// EventCountsOf 批量取会话的事件数（向量路的长度归一化用）。
//
// 为什么按需查而不是塞进 VectorSet：向量内存是 64 MB 上限，再挂一列 int 会让
// "最多能装多少会话"变小；而这条 SQL 只在向量路真跑到时执行一次（≤40 个 id）。
func (d *DB) EventCountsOf(sids []string) (map[string]int, error) {
	out := make(map[string]int, len(sids))
	if len(sids) == 0 {
		return out, nil
	}
	q := `SELECT session_id, COUNT(*) FROM events WHERE session_id IN (` + placeholdersN(len(sids)) + `) GROUP BY session_id`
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
		var sid string
		var n int
		if err := rows.Scan(&sid, &n); err != nil {
			return out, err
		}
		out[sid] = n
	}
	return out, rows.Err()
}

// SaveVectors 写入会话向量。
//
// 只有**全量**构建才整表替换：`--limit N` 这类部分构建如果也 DELETE 全表，
// 剩下的会话向量会被静默清掉（实测 `vector build --limit 1` 把 480 个会话的向量打剩 1 个）。
// 部分构建按 (session_id) 覆盖自己那几行。
func (d *DB) SaveVectors(model string, rows []VectorRow) error {
	return d.SaveVectorsPartial(model, rows, false)
}

// SaveVectorsPartial partial=false 时整表替换（全量重建）；true 时只覆盖这些会话的行。
func (d *DB) SaveVectorsPartial(model string, rows []VectorRow, partial bool) error {
	dim := 0
	if len(rows) > 0 {
		dim = len(rows[0].Vec)
	}
	tx, err := d.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !partial {
		if _, err := tx.Exec("DELETE FROM session_vectors"); err != nil {
			return err
		}
	} else {
		// 只删本次要写的那些会话（按段整体覆盖，避免新旧段混在一起）
		seen := map[string]struct{}{}
		for _, r := range rows {
			if _, dup := seen[r.SessionID]; dup {
				continue
			}
			seen[r.SessionID] = struct{}{}
			if _, err := tx.Exec("DELETE FROM session_vectors WHERE session_id = ?", r.SessionID); err != nil {
				return err
			}
		}
	}
	stmt, err := tx.Prepare(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at)
		VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	ts := NowMS()
	for _, r := range rows {
		if len(r.Vec) != dim {
			return fmt.Errorf("%s/%s: 向量维度 %d，与首条 %d 不一致", r.SessionID, r.Seg, len(r.Vec), dim)
		}
		if _, err := stmt.Exec(r.SessionID, r.Seg, model, dim, vecmath.EncodeVec(r.Vec), ts); err != nil {
			return fmt.Errorf("写会话向量 %s/%s: %w", r.SessionID, r.Seg, err)
		}
	}
	return tx.Commit()
}

// LoadVectors 读全部向量并按行归一化；超过 maxDocs 行时截断（防大库顶穿常驻内存）。
func (d *DB) LoadVectors(maxDocs int) (*VectorSet, string, error) {
	lim := ""
	if maxDocs > 0 {
		lim = fmt.Sprintf(" LIMIT %d", maxDocs)
	}
	rows, err := d.R().Query("SELECT session_id, seg, model, dim, vec FROM session_vectors" + lim)
	if err != nil {
		return nil, "", vecmath.ErrNoModel
	}
	defer rows.Close()
	set := &VectorSet{}
	model := ""
	for rows.Next() {
		var id, seg, mod string
		var dim int
		var blob []byte
		if err := rows.Scan(&id, &seg, &mod, &dim, &blob); err != nil {
			return nil, "", err
		}
		if set.K == 0 {
			set.K = dim
			model = mod
		}
		if dim != set.K {
			return nil, "", fmt.Errorf("%s: 维度 %d 与首条 %d 不一致（换过模型？重跑 vector build）", id, dim, set.K)
		}
		vec, err := vecmath.DecodeVec(blob, dim)
		if err != nil {
			return nil, "", fmt.Errorf("%s/%s: %w", id, seg, err)
		}
		normalize(vec)
		set.IDs = append(set.IDs, id)
		set.Segs = append(set.Segs, seg)
		set.Vecs = append(set.Vecs, vec...)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	return set, model, nil
}

// TopSessions 按会话取最大余弦（max-pool），返回 >= min 的前 top 个会话。
// 查询向量由 embedding 服务给出（通常已归一化），这里再除一次自身模，语义与 lsa.TopK 一致。
func (s *VectorSet) TopSessions(q []float32, min float64, top int) []vecmath.Scored {
	if s == nil || q == nil || s.K == 0 || len(q) != s.K {
		return nil
	}
	qn := 0.0
	for _, v := range q {
		qn += float64(v) * float64(v)
	}
	qn = math.Sqrt(qn)
	if qn == 0 {
		return nil
	}
	best := map[string]float64{}
	for i, id := range s.IDs {
		base := i * s.K
		dot := 0.0
		for j := 0; j < s.K; j++ {
			dot += float64(q[j]) * float64(s.Vecs[base+j])
		}
		if c := dot / qn; c > best[id] {
			best[id] = c
		}
	}
	out := make([]vecmath.Scored, 0, len(best))
	for id, c := range best {
		if c >= min {
			out = append(out, vecmath.Scored{ID: id, Score: c})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].ID < out[j].ID
	})
	if top > 0 && len(out) > top {
		out = out[:top]
	}
	return out
}

// VectorCounts 段数、会话数、维度与模型（stats 用；空表返回 0 而不是错误）。
func (d *DB) VectorCounts() (segs int, dim int, model string, err error) {
	if err = d.R().QueryRow("SELECT COUNT(*) FROM session_vectors").Scan(&segs); err != nil {
		// 不要把"表不存在"译成 ErrNoModel：那会让用户按"向量没建"去查，而真因是库缺对象
		// （2026-11-26 事故：session_vectors 整张表不见，tier=pro 的英文召回掉了 6 倍）。
		if strings.Contains(err.Error(), "no such table") {
			return 0, 0, "", fmt.Errorf("库缺 session_vectors 表（schema 漂移）→ mnemo db repair: %w", err)
		}
		return 0, 0, "", vecmath.ErrNoModel
	}
	if segs == 0 {
		return 0, 0, "", nil
	}
	if err = d.R().QueryRow("SELECT dim, model FROM session_vectors LIMIT 1").Scan(&dim, &model); err != nil {
		return 0, 0, "", err
	}
	return segs, dim, model, nil
}

// VectorCoverage 有多少**会话**有向量、总共有多少会话（快照过期时这个数是关键信号）。
func (d *DB) VectorCoverage() (with, total int, err error) {
	if err = d.R().QueryRow(`SELECT
		(SELECT COUNT(DISTINCT session_id) FROM session_vectors),
		(SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL)`).Scan(&with, &total); err != nil {
		return 0, 0, err
	}
	return with, total, nil
}

// VectorBuiltAt 最近一次构建时间（ms，0 = 没建过）。
func (d *DB) VectorBuiltAt() (int64, error) {
	var v *int64
	if err := d.R().QueryRow(`SELECT MAX(built_at) FROM session_vectors`).Scan(&v); err != nil || v == nil {
		return 0, nil
	}
	return *v, nil
}

// normalize 就地归一化（余弦只需要方向）。
func normalize(v []float32) {
	var sum float64
	for _, f := range v {
		sum += float64(f) * float64(f)
	}
	if sum <= 0 {
		return
	}
	inv := float32(1 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
}

// LoadVectorsByBytes 按**字节预算**加载向量（比按行数安全：每行 = dim×4 字节，行数上限会随维度漂移）。
// 超出预算时按插入顺序截断（同一会话的多段尽量一起进来，不是严格保证），并返回被丢弃的行数。
func (d *DB) LoadVectorsByBytes(maxBytes int) (*VectorSet, string, error) {
	set, model, err := d.LoadVectors(0)
	if err != nil {
		return nil, "", err
	}
	rowBytes := set.K * 4
	if maxBytes <= 0 || rowBytes <= 0 {
		return set, model, nil
	}
	maxRows := maxBytes / rowBytes
	if set.N() <= maxRows {
		return set, model, nil
	}
	keep := maxRows
	out := &VectorSet{K: set.K}
	out.IDs = append(out.IDs, set.IDs[:keep]...)
	out.Segs = append(out.Segs, set.Segs[:keep]...)
	out.Vecs = append(out.Vecs, set.Vecs[:keep*set.K]...)
	return out, model, nil
}

// SessionsNeedingVectors 需要（重新）建向量的会话：
//   - 一条向量都没有的（新会话）；
//   - 有向量但模型不是当前模型的（换 embedding 服务之后的过渡态）；
//   - 有向量但最后一条事件比 built_at 还新的（会话在继续长）。
//
// 为什么按"会话"而不是"向量行"：一个会话有多段，任何一段缺失/过期都该整会话重建，
// 否则新老文本会混在同一份画像里。
func (d *DB) SessionsNeedingVectors(model string, limit int) ([]string, error) {
	lim := ""
	if limit > 0 {
		lim = fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := d.R().Query(`SELECT s.id FROM sessions s
		WHERE s.deleted_at IS NULL AND (
			NOT EXISTS (SELECT 1 FROM session_vectors v WHERE v.session_id = s.id)
			OR EXISTS (SELECT 1 FROM session_vectors v WHERE v.session_id = s.id AND v.model <> ?1)
			OR EXISTS (SELECT 1 FROM session_vectors v WHERE v.session_id = s.id
				AND v.built_at < COALESCE((SELECT MAX(ts) FROM events e WHERE e.session_id = s.id), 0))
		)
		ORDER BY s.started_at, s.id`+lim, model)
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
