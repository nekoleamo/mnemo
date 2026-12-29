package store

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/vecmath"
)

// 事实向量（R1，2026-12-01）。
//
// 为什么存在：结论层（facts 796 / cards 602 / notes 204）的内容全在库里，但注入里
// **一条都进不去**（实测近 500 次注入：会话语片段 97%、笔记 3%、facts/cards 0%）。
// 根因不是权重 —— 把卡路权重从 0 开到 0.5、闸门放到"永远算卡路"，注入结果**逐字节不变**：
// 这些正文全是中文结论，而问题多是英文/复述问法，词法、bigram、短语通道天然打不中。
// 它们的共同缺口是**没有向量**（`embeddings` 表早就留了 `note|fact|page` 的坑，只有 doc 在用）。
//
// 存法沿用 doc 段的约定（同表同编码：int8 × scale），不新开表：事实的生命周期跟着
// `facts` 行走，多一张表只会多一套级联清理。

// FactVectorRow 一条事实向量（写入用）。
type FactVectorRow struct {
	FactID int64
	Vec    []int8
	Scale  float32
}

// FactVectorSet 全量事实向量（查询侧一次载入，Go 内暴力点积：几百条 × 1024 维不值得上 ANN）。
type FactVectorSet struct {
	IDs   []int64
	Dim   int
	Data  [][]byte // 直接引用 SQLite 读出的 blob（不复制）
	Norms []float32
	Model string
}

// N 载入的事实数。
func (s *FactVectorSet) N() int {
	if s == nil {
		return 0
	}
	return len(s.IDs)
}

// Top 查询向量 × 全量事实向量，返回余弦最高的 top 条。
//
// 量化口径与 DocVectorSet.TopChunks 一致：库里存 int8 × scale，查询向量是 float32，
// 余弦里 scale 分子分母各一个、正好约掉，所以直接整数点积除以整数模长。
func (s *FactVectorSet) Top(q []float32, min float64, top int) []vecmath.Scored {
	if s == nil || s.Dim == 0 || len(q) != s.Dim || top <= 0 {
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
	type cand struct {
		pos   int
		score float64
	}
	cands := make([]cand, 0, len(s.IDs))
	for i := range s.IDs {
		if s.Norms[i] == 0 {
			continue
		}
		seg := s.Data[i]
		// 行长度边界：Int8Dot(q, seg) 要求 len(seg) <= len(q)，长度异常的行跳过该行
		// （与 VectorSet.TopSessions 同一道守卫），不让越界 panic 把整条召回打挂。
		if len(seg) != s.Dim {
			continue
		}
		dot := vecmath.Int8Dot(q, seg)
		cos := float64(dot) / (float64(qn) * float64(s.Norms[i]))
		if cos < min {
			continue
		}
		cands = append(cands, cand{pos: i, score: cos})
	}
	sort.SliceStable(cands, func(a, b int) bool { return cands[a].score > cands[b].score })
	out := make([]vecmath.Scored, 0, top)
	for _, c := range cands {
		if len(out) >= top {
			break
		}
		out = append(out, vecmath.Scored{ID: fmt.Sprint(s.IDs[c.pos]), Score: c.score})
	}
	return out
}

// SaveFactVectors 写入事实向量（partial=true 只覆盖本次给出的 id，不整表清空）。
func (d *DB) SaveFactVectors(model string, rows []FactVectorRow, partial bool) error {
	if d.w == nil {
		return ErrReadOnly
	}
	if len(rows) == 0 && partial {
		return nil
	}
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
		// 换模型/全量重建：旧空间的向量必须一起清掉（混着算余弦没有意义）。
		if _, err := tx.Exec(`DELETE FROM embeddings WHERE chunk_kind = 'fact'`); err != nil {
			return err
		}
	}
	stmt, err := tx.Prepare(`INSERT INTO embeddings(chunk_kind, chunk_id, model, dim, vec)
		VALUES ('fact', ?, ?, ?, ?)
		ON CONFLICT(chunk_kind, chunk_id, model) DO UPDATE SET dim = excluded.dim, vec = excluded.vec`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, r := range rows {
		if len(r.Vec) != dim {
			return fmt.Errorf("fact %d: 向量维度 %d，与首条 %d 不一致", r.FactID, len(r.Vec), dim)
		}
		if _, err := stmt.Exec(r.FactID, model, dim, vecmath.EncodeInt8Vec(r.Vec, r.Scale)); err != nil {
			return fmt.Errorf("写事实向量 %d: %w", r.FactID, err)
		}
	}
	return tx.Commit()
}

// LoadFactVectors 载入某个模型的全量事实向量。
//
// JOIN facts 过滤掉已被删掉/取代的行（否则 `vector stats` 会撒谎：库里 800 条向量、
// 实际只有 790 条能召回）。维度不一致直接报错，理由同 doc 段。
func (d *DB) LoadFactVectors(model string) (*FactVectorSet, error) {
	rows, err := d.r[0].Query(`SELECT e.chunk_id, e.dim, e.vec FROM embeddings e
		JOIN facts f ON f.id = e.chunk_id
		WHERE e.chunk_kind = 'fact' AND e.model = ? AND f.state = 'active'
		ORDER BY e.chunk_id`, model)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return &FactVectorSet{Model: model}, nil // v0.1.0 之前的老库没有 embeddings 表
		}
		return nil, err
	}
	defer rows.Close()
	set := &FactVectorSet{Model: model}
	for rows.Next() {
		var id int64
		var dim int
		var blob []byte
		if err := rows.Scan(&id, &dim, &blob); err != nil {
			return nil, err
		}
		if set.Dim == 0 {
			set.Dim = dim
		} else if dim != set.Dim {
			return nil, fmt.Errorf("事实向量维度不一致：%d vs %d（换过 embedding 模型？先 mnemo fact index --force）",
				dim, set.Dim)
		}
		// 存储布局 = 4 字节 scale 头 + dim 字节 int8（与 doc 段同一套 EncodeInt8Vec）。
		// 忘掉这个 4 字节头会让"长度校验"把正确数据判成坏数据（实踩一次：1028 vs 1024）。
		if len(blob) != dim+4 {
			return nil, fmt.Errorf("事实向量 %d: %d 字节，库里记 %d 维（应为 %d 字节）", id, len(blob), dim, dim+4)
		}
		body := blob[4:]
		set.IDs = append(set.IDs, id)
		set.Data = append(set.Data, body)
		set.Norms = append(set.Norms, vecmath.Int8Norm(body))
	}
	return set, rows.Err()
}

// FactVectorStats 事实向量覆盖（`mnemo fact index` 与 doctor 用）。
func (d *DB) FactVectorStats() (embedded, active int, model string, err error) {
	if e := d.R().QueryRow(`SELECT COUNT(*) FROM facts WHERE state = 'active'`).Scan(&active); e != nil {
		return 0, 0, "", e
	}
	rows, err := d.R().Query(`SELECT model, COUNT(*) FROM embeddings WHERE chunk_kind = 'fact' GROUP BY model`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0, active, "", nil
		}
		return 0, active, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var m string
		var n int
		if err := rows.Scan(&m, &n); err != nil {
			return 0, active, "", err
		}
		if n > embedded {
			embedded, model = n, m
		}
	}
	return embedded, active, model, rows.Err()
}

// FactsByIDs 按 id 取事实（渲染结论行用）。
func (d *DB) FactsByIDs(ids []int64) (map[int64]Fact, error) {
	out := make(map[int64]Fact, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	q := `SELECT id, COALESCE(project,''), COALESCE(subject,''), COALESCE(subject_raw,''), claim,
		COALESCE(state,''), COALESCE(session_id,''), COALESCE(built_at,0), COALESCE(event_ids,'')
		FROM facts WHERE id IN (` + placeholdersN(len(ids)) + `)`
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := d.R().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f Fact
		if err := rows.Scan(&f.ID, &f.Project, &f.Subject, &f.SubjectRaw, &f.Claim, &f.State, &f.SessionID, &f.BuiltAt, &f.EventIDs); err != nil {
			return nil, err
		}
		out[f.ID] = f
	}
	return out, rows.Err()
}
