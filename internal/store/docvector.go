package store

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/vecmath"
)

// 文档段向量（A2，pro 档）。
//
// 存在 v0.1.0 就有的 `embeddings` 骨架里：`chunk_kind='doc'`、`chunk_id=doc_chunks.id`。
// **不新开表**（方案 §2.3 写死）：doc 段的生命周期跟着 `doc_chunks` 走，
// 换一张表只会多一套级联清理要维护。
//
// 为什么不复用 `session_vectors`：那张表按 TEXT 会话 id 分键，doc 段是整数 chunk_id；
// 硬套要么加一列 kind 要么把 id 转字符串，两种都把"会话向量"这条主链路的读路径弄脏。

// DocVectorRow 一段文档向量（写入用）。
type DocVectorRow struct {
	ChunkID int64
	Vec     []int8
	Scale   float32
}

// DocVectorSet 全量文档向量（查询侧一次载入，Go 内暴力点积）。
//
// 扁平存（而不是 [][]int8）：5810 段 × 1024 维，切片的头开销与 GC 压力都在"每段一个切片"上，
// 摊平之后只剩一次分配。
type DocVectorSet struct {
	IDs    []int64
	DocIDs []int64 // 每个段属于哪个文件（向量路按文件限流用：同一份文件的 20 段会挤掉别人）
	Dim    int
	// Data 每段一条 []byte（int8 原样），**直接引用 SQLite 读出的 blob**（不复制）。
	// 复制一遍 5810×1024 要多花 ~6 ms，而这段数据只在查询期活着（方案 §4.3 的堆预算）。
	Data [][]byte
	// Norms 载入时算好的模长：查询侧只算点积，全扫从 ~7 ms 降到 ~4 ms。
	Norms []float32
	Model string
}

// N 载入的段数。
func (s *DocVectorSet) N() int {
	if s == nil {
		return 0
	}
	return len(s.IDs)
}

// TopChunks 查询向量 × 全量段向量，返回余弦最高的 top 段（ID 降序稳定）。
//
// 量化口径：库里存的是 int8 × scale，查询向量是 float32。余弦里 **scale 正好约掉**
// （分子有一个 scale、分母的模长也有一个），所以这里直接用整数点积除以整数模长 ——
// 多乘一次 scale 会把余弦整体缩小三个数量级（2026-11-29 实踩：全库分数都是 0.001，
// 排序退化成噪声，跨语言一条也提不上来）。误差就只剩 int8 的舍入（≤1/254）。
// TopChunks 查询向量 × 全量段向量，返回余弦最高的 top 个段。
//
// perDoc>0 时限制每份文件最多贡献几段：**同一份文件的 14 段会挤满 20 条候选**，
// 而 doc-30 的真值是"文件"、跨语言问的答案往往在另一份文件里（实测扫描 §110）。
// 限流是便宜的多样化手段：先按余弦排，再按文件名额截断。
func (s *DocVectorSet) TopChunks(q []float32, min float64, top, perDoc int) []vecmath.Scored {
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
		dot := float32(0)
		for d := 0; d < s.Dim; d++ {
			dot += q[d] * float32(int8(seg[d]))
		}
		cos := float64(dot) / (float64(qn) * float64(s.Norms[i]))
		if cos < min {
			continue
		}
		cands = append(cands, cand{pos: i, score: cos})
	}
	sort.SliceStable(cands, func(a, b int) bool { return cands[a].score > cands[b].score })
	per := map[int64]int{}
	out := make([]vecmath.Scored, 0, top)
	for _, c := range cands {
		if len(out) >= top {
			break
		}
		if perDoc > 0 {
			d := s.DocIDs[c.pos]
			if per[d] >= perDoc {
				continue
			}
			per[d]++
		}
		out = append(out, vecmath.Scored{ID: fmt.Sprint(s.IDs[c.pos]), Score: c.score})
	}
	return out
}

// SaveDocVectors 写入文档段向量。
//
// partial=false（全量重建）先清空整张 doc 段；partial=true 只覆盖本次给出的 chunk
// —— `--limit` 的部分构建如果也清表，剩下的段会被静默清掉（session 侧踩过这个坑，
// 见 SaveVectorsPartial 的注释）。
func (d *DB) SaveDocVectors(model string, rows []DocVectorRow, partial bool) error {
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
		if _, err := tx.Exec(`DELETE FROM embeddings WHERE chunk_kind = 'doc'`); err != nil {
			return err
		}
	}
	stmt, err := tx.Prepare(`INSERT INTO embeddings(chunk_kind, chunk_id, model, dim, vec)
		VALUES ('doc', ?, ?, ?, ?)
		ON CONFLICT(chunk_kind, chunk_id, model) DO UPDATE SET dim = excluded.dim, vec = excluded.vec`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, r := range rows {
		if len(r.Vec) != dim {
			return fmt.Errorf("doc chunk %d: 向量维度 %d，与首条 %d 不一致", r.ChunkID, len(r.Vec), dim)
		}
		if _, err := stmt.Exec(r.ChunkID, model, dim, vecmath.EncodeInt8Vec(r.Vec, r.Scale)); err != nil {
			return fmt.Errorf("写文档向量 %d: %w", r.ChunkID, err)
		}
	}
	return tx.Commit()
}

// LoadDocVectors 载入某个模型的全量文档段向量。
//
// 维度不一致直接报错（换过模型/换过维度 ⇒ 向量空间不同，混着算余弦没有意义）。
func (d *DB) LoadDocVectors(model string) (*DocVectorSet, error) {
	rows, err := d.r[0].Query(`SELECT e.chunk_id, e.dim, e.vec, c.doc_id FROM embeddings e
		JOIN doc_chunks c ON c.id = e.chunk_id
		WHERE e.chunk_kind = 'doc' AND e.model = ? ORDER BY e.chunk_id`, model)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return &DocVectorSet{Model: model}, nil // v0.1.0 之前的老库没有 embeddings 表
		}
		return nil, err
	}
	defer rows.Close()
	set := &DocVectorSet{Model: model}
	for rows.Next() {
		var id, docID int64
		var dim int
		var blob []byte
		if err := rows.Scan(&id, &dim, &blob, &docID); err != nil {
			return nil, err
		}
		if set.Dim == 0 {
			set.Dim = dim
		}
		if dim != set.Dim {
			return nil, fmt.Errorf("doc chunk %d: 维度 %d 与首条 %d 不一致（换过模型？重跑 vector build --kind doc）",
				id, dim, set.Dim)
		}
		if len(blob) != dim+4 {
			return nil, fmt.Errorf("doc chunk %d: 向量 %d 字节，库里记 %d 维（应为 %d 字节）",
				id, len(blob), dim, dim+4)
		}
		var nn float32
		for _, b := range blob[4:] {
			x := float32(int8(b))
			nn += x * x
		}
		set.IDs = append(set.IDs, id)
		set.DocIDs = append(set.DocIDs, docID)
		set.Data = append(set.Data, blob[4:])
		set.Norms = append(set.Norms, float32(math.Sqrt(float64(nn))))
	}
	return set, rows.Err()
}

// DocVectorCoverage 覆盖：已建向量的段数 / 总段数（model 空 = 任意模型）。
func (d *DB) DocVectorCoverage(model string) (with, total int, err error) {
	if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM doc_chunks`).Scan(&total); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	// 必须 JOIN doc_chunks：段被删（摘掉一棵树/重建索引）之后 embeddings 里的行还在，
	// 只数 embeddings 会报出 "5810/5808" 这种覆盖率 >100% 的假数字。
	q := `SELECT COUNT(*) FROM embeddings e JOIN doc_chunks c ON c.id = e.chunk_id
		WHERE e.chunk_kind = 'doc'`
	var args []any
	if model != "" {
		q += ` AND e.model = ?`
		args = append(args, model)
	}
	if err := d.r[0].QueryRow(q, args...).Scan(&with); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0, total, nil
		}
		return 0, total, err
	}
	return with, total, nil
}

// DocVectorModel 库里 doc 段向量用的模型（多模型 = 换过模型没清，返回第一个并让调用方自己看 stats）。
type DocVectorModel struct {
	Model  string
	Dim    int
	Chunks int
}

// DocVectorModels 按模型聚合已建向量的段数（`vector stats --kind doc` 用）。
func (d *DB) DocVectorModels() ([]DocVectorModel, error) {
	rows, err := d.r[0].Query(`SELECT model, dim, COUNT(*) FROM embeddings
		WHERE chunk_kind = 'doc' GROUP BY model, dim ORDER BY model`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []DocVectorModel
	for rows.Next() {
		var m DocVectorModel
		if err := rows.Scan(&m.Model, &m.Dim, &m.Chunks); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// PruneDocVectors 删掉"段已经不存在"的孤儿向量，返回删了多少行。
//
// 为什么要单独一个动作：`doc rm` / 重建索引都会换 chunk id，而 embeddings 不跟着级联
// （它按 chunk_id 存，没有外键到 doc_chunks）。孤儿不会算错余弦（LoadDocVectors 会 JOIN
// 过滤），但会让 volume/覆盖率数字撒谎，也让"库里到底有多少向量"永远对不上。
func (d *DB) PruneDocVectors() (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	res, err := d.w.Exec(`DELETE FROM embeddings WHERE chunk_kind = 'doc'
		AND chunk_id NOT IN (SELECT id FROM doc_chunks)`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0, nil
		}
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ClearDocVectors 删掉全部 doc 段向量（回滚用），返回删了多少行。
func (d *DB) ClearDocVectors() (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	res, err := d.w.Exec(`DELETE FROM embeddings WHERE chunk_kind = 'doc'`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0, nil
		}
		return 0, err
	}
	n, _ := res.RowsAffected()
	// 水位一起清：留着水位会让下次增量构建"跳过所有文件"，而向量已经没了。
	if err := d.MetaSet(docVecStateKey, ""); err != nil {
		return n, err
	}
	return n, nil
}

// docVecStateKey 增量构建的水位（meta 里一行 JSON）。
//
// 为什么不塞进 embeddings 表：那张表的每一行是"一个段"，而增量判据是**文件**级的
// （docs.mtime + bytes）；按段存要么重复 14 遍、要么再开一列区分"元数据行"，
// 两种都比一行 JSON 更难读。
const docVecStateKey = "docvec_state"

// DocVecState 增量构建水位：doc_id → "mtime:bytes"。
type DocVecState struct {
	Model   string            `json:"model"`
	BuiltAt int64             `json:"built_at,omitempty"`
	Files   map[string]string `json:"files"`
}

// DocVectorState 读水位。空值/坏 JSON/模型不符一律当"没建过"——
// 水位是**跳过判据**，读不出来时唯一安全的动作是全量重建。
func (d *DB) DocVectorState(model string) DocVecState {
	var st DocVecState
	v, err := d.MetaGet(docVecStateKey)
	if err != nil || strings.TrimSpace(v) == "" {
		return DocVecState{Model: model, Files: map[string]string{}}
	}
	if err := json.Unmarshal([]byte(v), &st); err != nil {
		return DocVecState{Model: model, Files: map[string]string{}}
	}
	if st.Model != model || st.Files == nil {
		return DocVecState{Model: model, Files: map[string]string{}}
	}
	return st
}

// SaveDocVectorState 写水位。
func (d *DB) SaveDocVectorState(st DocVecState) error {
	if st.Files == nil {
		st.Files = map[string]string{}
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return d.MetaSet(docVecStateKey, string(b))
}

// DocChunksOfDoc 一个文件的所有段（建向量时按文件分块请求）。
func (d *DB) DocChunksOfDoc(docID int64) ([]DocChunk, error) {
	rows, err := d.r[0].Query(`SELECT id, doc_id, line_from, line_to, text, COALESCE(heading,'')
		FROM doc_chunks WHERE doc_id = ? ORDER BY line_from, id`, docID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DocChunk
	for rows.Next() {
		var c DocChunk
		if err := rows.Scan(&c.ID, &c.DocID, &c.LineFrom, &c.LineTo, &c.Text, &c.Heading); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
