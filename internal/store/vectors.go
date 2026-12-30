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
//
// 编码：与 doc 段/fact 向量同一套「int8 × scale」落盘（[4B scale][dim B int8]，长度 = dim+4）。
// 三层里会话层原来是 f32 异类：1024 维 × 17k 段 = 70 MB，正好顶穿 64 MB 的加载预算，
// 于是 LoadVectorsByBytes 只能截断 —— 截掉的还是最新的行（旧实现按插入序/主键序保留前缀）。
// int8 之后同样的 17k 段 ≈ 18 MB，全量进内存，截断只剩大库才会触发（且按会话新旧保最新）。

// VectorRow 一段会话向量。
type VectorRow struct {
	SessionID string
	Seg       string
	Vec       []float32
}

// VectorSet 整库向量的内存表示（一段一行）。
//
// 内存里只有**一种**向量形态：归一化后量化的 int8（Data + Norms，每维 1 字节）。
// 旧 f32 行进内存时也折成 int8（decodeSessionRow），所以 Data/Norms 与 IDs 逐行对齐。
type VectorSet struct {
	K    int
	IDs  []string // 与 Data/Norms 按行对齐（同一会话可能出现多次）
	Segs []string //
	// Data[i] = 第 i 行的 int8 向量体（K 字节，直接引用 SQLite 读出的 blob，不复制）；
	// Norms[i] = 该体的整数模长（scale 在余弦里约掉，只用整数模长）。
	Data  [][]byte
	Norms []float32
	// Vecs 手工构造的扁平 f32 形态（单测 / 基准）；LoadVectors 不填 —— Data 非空走 int8 口径。
	Vecs []float32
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
//
// 落盘形态是 int8：归一化 → QuantizeInt8 → [4B scale][dim B int8]（与 doc 段/fact 同口径，
// 见 vecmath.EncodeInt8Vec）。dim 列含义不变（原始维度，不是字节数）。
func (d *DB) SaveVectorsPartial(model string, rows []VectorRow, partial bool) error {
	if d.w == nil {
		return ErrReadOnly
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
		q, scale := vecmath.QuantizeNormalized(r.Vec)
		if _, err := stmt.Exec(r.SessionID, r.Seg, model, dim, vecmath.EncodeInt8Vec(q, scale), ts); err != nil {
			return fmt.Errorf("写会话向量 %s/%s: %w", r.SessionID, r.Seg, err)
		}
	}
	return tx.Commit()
}

// VectorModelCount 某个模型在 session_vectors 里占多少段。
type VectorModelCount struct {
	Model string
	Rows  int
}

// VectorModels 表内出现过的模型（按段数降序；doctor 与混合模型判定用）。
func (d *DB) VectorModels() ([]VectorModelCount, error) {
	rows, err := d.R().Query(`SELECT model, COUNT(*) FROM session_vectors GROUP BY model ORDER BY 2 DESC, 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VectorModelCount
	for rows.Next() {
		var m VectorModelCount
		if err := rows.Scan(&m.Model, &m.Rows); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// VectorDims 表内出现过的维度数（doctor 的「同模型混维度」体检用）。
//
// dims>1 时 sessionVecHeader 直接报错 → 召回向量路整条关闭（与混模型同性质）：
// doctor 要能单独报这一条，否则同模型混维度时体检仍报全绿。
func (d *DB) VectorDims() (int, error) {
	var n int
	if err := d.R().QueryRow(`SELECT COUNT(DISTINCT dim) FROM session_vectors`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// sessionVecHeader 全表的模型与维度（模型/维度不唯一即报错）。
//
// 为什么混模型必须报错而不是"用出现最多的那个"：同维度不同模型（换 4B 的过渡态）算出来的
// 余弦是两个向量空间的夹角 —— 看着能跑、结果全是垃圾，而 maintain 的自动增量重建
// （`SessionsNeedingVectors` 认模型不匹配）**必然**经过这个中间态。宁可让向量路整条关掉
// （调用方拿到 err 就降级到词法路），也不给混空间结果。
func (d *DB) sessionVecHeader() (model string, dim int, err error) {
	models, err := d.VectorModels()
	if err != nil {
		// 表缺失/读不了：调用方按"没有向量"降级（与 load 原有的 ErrNoModel 口径一致）
		return "", 0, vecmath.ErrNoModel
	}
	if len(models) == 0 {
		return "", 0, nil
	}
	if len(models) > 1 {
		parts := make([]string, 0, len(models))
		for _, m := range models {
			parts = append(parts, fmt.Sprintf("%s×%d", m.Model, m.Rows))
		}
		return "", 0, fmt.Errorf("session_vectors 混着 %d 个模型（%s）：不同向量空间不能混算（换模型/增量重建的过渡态）→ mnemo vector build --rebuild",
			len(models), strings.Join(parts, " · "))
	}
	var dims, maxDim int
	if err := d.R().QueryRow(`SELECT COUNT(DISTINCT dim), COALESCE(MAX(dim),0) FROM session_vectors`).Scan(&dims, &maxDim); err != nil {
		return "", 0, err
	}
	if dims > 1 {
		return "", 0, fmt.Errorf("session_vectors 里混着 %d 种维度（最大 %d）：换过模型？→ mnemo vector build --rebuild", dims, maxDim)
	}
	return models[0].Model, maxDim, nil
}

// decodeSessionRow 解一行落盘向量，返回内存形态（int8 向量体 + 整数模长）。
//
// 两种落盘形态按字节长度区分（不能依赖 vecmath.DecodeVec —— 它只认 4*k，遇 int8 直接报错）：
//   - 新行 int8：dim+4 字节 = [4B scale][dim B int8]，零拷贝取体；
//   - 旧行 f32 ：4*dim 字节，归一化后按同一套口径量化（偏差 <2%，与 doc/fact 一致）。
//
// legacy 表示这一行是 f32 旧行（stats/doctor 报未迁移段数用）。
func decodeSessionRow(blob []byte, dim int) (body []byte, norm float32, legacy bool, err error) {
	switch len(blob) {
	case dim + 4:
		body = blob[4:]
		return body, vecmath.Int8Norm(body), false, nil
	case dim * 4:
		v, derr := vecmath.DecodeVec(blob, dim)
		if derr != nil {
			return nil, 0, true, derr
		}
		normalize(v)
		q, _ := vecmath.QuantizeInt8(v)
		b := make([]byte, len(q))
		for i, x := range q {
			b[i] = byte(x)
		}
		return b, vecmath.Int8Norm(b), true, nil
	default:
		return nil, 0, false, fmt.Errorf("向量 %d 字节，既不是 int8（dim+4=%d）也不是 f32（4*dim=%d）", len(blob), dim+4, dim*4)
	}
}

// LoadVectors 读全部向量（内存里是归一化 int8 形态）；maxDocs>0 时按行截断。
//
// 表内模型/维度不唯一直接报错（见 sessionVecHeader）：宁可不走向量路，也不拿两个空间的数算余弦。
func (d *DB) LoadVectors(maxDocs int) (*VectorSet, string, error) {
	model, dim, err := d.sessionVecHeader()
	if err != nil {
		return nil, "", err
	}
	lim := ""
	if maxDocs > 0 {
		lim = fmt.Sprintf(" LIMIT %d", maxDocs)
	}
	rows, err := d.R().Query(`SELECT session_id, seg, model, dim, vec FROM session_vectors
		ORDER BY session_id, seg` + lim)
	if err != nil {
		return nil, "", vecmath.ErrNoModel
	}
	defer rows.Close()
	set := &VectorSet{K: dim}
	for rows.Next() {
		var id, seg, rmodel string
		var rdim int
		var blob []byte
		if err := rows.Scan(&id, &seg, &rmodel, &rdim, &blob); err != nil {
			return nil, "", err
		}
		// 逐行复核模型+维度：sessionVecHeader 是前置的独立查询（TOCTOU），扫描窗口里别进程
		// 写入换模型/换维度行时，不同向量空间会被静默混算（或 Int8Dot 越界 panic）。
		if rmodel != model {
			return nil, "", fmt.Errorf("%s/%s: 向量模型 %q 与表头模型 %q 不一致（扫描期间表被改写？）→ mnemo vector build --rebuild", id, seg, rmodel, model)
		}
		if rdim != set.K {
			return nil, "", fmt.Errorf("%s/%s: 向量维度 %d 与表头维度 %d 不一致（扫描期间表被改写？）→ mnemo vector build --rebuild", id, seg, rdim, set.K)
		}
		body, norm, _, derr := decodeSessionRow(blob, rdim)
		if derr != nil {
			return nil, "", fmt.Errorf("%s/%s: %w", id, seg, derr)
		}
		set.IDs = append(set.IDs, id)
		set.Segs = append(set.Segs, seg)
		set.Data = append(set.Data, body)
		set.Norms = append(set.Norms, norm)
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
		var c float64
		switch {
		case i < len(s.Data) && s.Data[i] != nil && i < len(s.Norms) && len(s.Data[i]) == s.K:
			// 常态：int8 向量体。scale 在分母里约掉 → 整数点积 / (|q| × 整数模长)
			// len(Data[i]) == s.K 是 Int8Dot 的下标边界（Vecmath.Int8Dot(q, body) 要求 len(body) <= len(q)）：
			// 行长度不对时跳过该行，不让越界 panic 把整条召回打挂。
			if s.Norms[i] == 0 {
				continue
			}
			c = float64(vecmath.Int8Dot(q, s.Data[i])) / (qn * float64(s.Norms[i]))
		default:
			// 手工构造的 f32 集合（基准/单测）：扁平 Vecs，按行号定位
			base := i * s.K
			if base+s.K > len(s.Vecs) {
				continue
			}
			dot := 0.0
			for j := 0; j < s.K; j++ {
				dot += float64(q[j]) * float64(s.Vecs[base+j])
			}
			c = dot / qn
		}
		if c > best[id] {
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

// VectorCounts 段数、维度与模型（stats 用；空表返回 0 而不是错误）。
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

// VectorForms 落盘编码形态统计：int8 段（dim+4 字节）/ 旧 f32 段（4*dim 字节）/ 两者都不是的坏行。
// `vector stats` 与 doctor 用它报「还有多少段没迁移」。
func (d *DB) VectorForms() (int8Rows, f32Rows, other int, err error) {
	if err = d.R().QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN LENGTH(vec) = dim + 4 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN LENGTH(vec) = 4 * dim THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN LENGTH(vec) NOT IN (dim + 4, 4 * dim) THEN 1 ELSE 0 END), 0)
		FROM session_vectors`).Scan(&int8Rows, &f32Rows, &other); err != nil {
		return 0, 0, 0, err
	}
	return int8Rows, f32Rows, other, nil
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

// VectorBudgetPlan 64 MB 预算内装得下哪些会话（doctor 的覆盖率 与 LoadVectorsByBytes 共用这一处判定）。
type VectorBudgetPlan struct {
	KeptRows, TotalRows          int
	KeptSessions, TotalSessions  int
	DroppedRows, DroppedSessions int
	KeptBytes, TotalBytes        int
}

// VectorBudgetPlan 按**会话新旧**逐个整会话装进 maxBytes 预算。
//
//   - 会话新旧 = sessions.started_at（与 vector build 的排序同源；同刻按 id 定序）；
//   - **以会话为单位**整体收下：不许把同一会话的多段截一半（那是半份画像，max-pool 会偏）；
//   - 一个会话装不下就停（后面的更旧，全丢），并给出被丢的段数/会话数；
//   - 字节按落盘 blob 的实际长度算（int8 = dim+4，旧 f32 行 = 4*dim，过渡期混存也对）。
//
// maxBytes<=0 = 不限。
func (d *DB) VectorBudgetPlan(maxBytes int) (VectorBudgetPlan, error) {
	var p VectorBudgetPlan
	rows, err := d.R().Query(`SELECT v.session_id, COUNT(*), SUM(LENGTH(v.vec)), COALESCE(s.started_at, 0)
		FROM session_vectors v LEFT JOIN sessions s ON s.id = v.session_id
		GROUP BY v.session_id
		ORDER BY 4 DESC, v.session_id`)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	full, stopped := maxBytes <= 0, false
	for rows.Next() {
		var sid string
		var n, bytes int
		var started int64
		if err := rows.Scan(&sid, &n, &bytes, &started); err != nil {
			return p, err
		}
		p.TotalRows += n
		p.TotalSessions++
		p.TotalBytes += bytes
		if !stopped && (full || p.KeptBytes+bytes <= maxBytes) {
			p.KeptRows += n
			p.KeptSessions++
			p.KeptBytes += bytes
			continue
		}
		stopped = true
		p.DroppedRows += n
		p.DroppedSessions++
	}
	return p, rows.Err()
}

// LoadVectorsByBytes 按**字节预算**加载会话向量（按行数封顶不安全：行数上限会随维度漂移）。
//
// 超预算时按会话新旧保留最新（最旧的整会话截掉），判定与 doctor 的覆盖率同源（VectorBudgetPlan）。
func (d *DB) LoadVectorsByBytes(maxBytes int) (*VectorSet, string, error) {
	model, dim, err := d.sessionVecHeader()
	if err != nil {
		return nil, "", err
	}
	plan, err := d.VectorBudgetPlan(maxBytes)
	if err != nil {
		return nil, "", vecmath.ErrNoModel
	}
	if plan.TotalRows == 0 {
		return &VectorSet{}, model, nil
	}
	// 与 VectorBudgetPlan 同一排序：预算内的会话是这条序的前缀
	rows, err := d.R().Query(`SELECT v.session_id, v.seg, v.model, v.dim, v.vec
		FROM session_vectors v LEFT JOIN sessions s ON s.id = v.session_id
		ORDER BY COALESCE(s.started_at, 0) DESC, v.session_id, v.seg`)
	if err != nil {
		return nil, "", vecmath.ErrNoModel
	}
	defer rows.Close()
	set := &VectorSet{K: dim}
	kept := 0
	for rows.Next() {
		if kept >= plan.KeptRows {
			break
		}
		var id, seg, rmodel string
		var rdim int
		var blob []byte
		if err := rows.Scan(&id, &seg, &rmodel, &rdim, &blob); err != nil {
			return nil, "", err
		}
		// 与 LoadVectors 同：逐行复核模型+维度，不依赖前置 sessionVecHeader（TOCTOU）。
		if rmodel != model {
			return nil, "", fmt.Errorf("%s/%s: 向量模型 %q 与表头模型 %q 不一致（扫描期间表被改写？）→ mnemo vector build --rebuild", id, seg, rmodel, model)
		}
		if rdim != set.K {
			return nil, "", fmt.Errorf("%s/%s: 向量维度 %d 与表头维度 %d 不一致（扫描期间表被改写？）→ mnemo vector build --rebuild", id, seg, rdim, set.K)
		}
		body, norm, _, derr := decodeSessionRow(blob, rdim)
		if derr != nil {
			return nil, "", fmt.Errorf("%s/%s: %w", id, seg, derr)
		}
		set.IDs = append(set.IDs, id)
		set.Segs = append(set.Segs, seg)
		set.Data = append(set.Data, body)
		set.Norms = append(set.Norms, norm)
		kept++
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	return set, model, nil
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
