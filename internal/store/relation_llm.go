package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// 两段式抽带类型关系（B2，方案 §3.5）。
//
// 闭集 4 类 + 每条必带 evidence（event id）。工程原则只有一条：**宁可不写，不可猜**
// —— 模型回的字面 key 先按 B1 的 norm 对齐，对不上就拒收并计数；所有拒收原因都要能在
// `ent rel stats` 里看见分布，否则"精度低"会变成一个没法定位的结论。
//
// 水位（哪些会话抽过）存在 `meta.rel_state`：不新开列/表（v14 已定案"表先建、数据后填"），
// 而"抽出 0 条"是合法结局，必须有地方记一笔，否则那批会话会被永远重跑。

// LLMRelTypes 闭集四类（顺序即文档顺序，`--types` 校验与报告都按它）。
var LLMRelTypes = []string{"depends_on", "replaced_by", "runs_on", "caused_by"}

// relStateKey 水位所在 meta 键。
const relStateKey = "rel_state"

// RelState 关系层水位：session → 抽取时间（ms）。
type RelState struct {
	BuiltAt  int64            `json:"built_at,omitempty"`
	Sessions map[string]int64 `json:"sessions"`
}

// RelationState 读水位。坏 JSON 一律当"没抽过"（水位只是跳过判据，读不出来时唯一安全的动作是重抽）。
func (d *DB) RelationState() RelState {
	st := RelState{Sessions: map[string]int64{}}
	v, err := d.MetaGet(relStateKey)
	if err != nil || strings.TrimSpace(v) == "" {
		return st
	}
	if err := json.Unmarshal([]byte(v), &st); err != nil || st.Sessions == nil {
		return RelState{Sessions: map[string]int64{}}
	}
	return st
}

// SaveRelationState 写水位。
func (d *DB) SaveRelationState(st RelState) error {
	if st.Sessions == nil {
		st.Sessions = map[string]int64{}
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return d.MetaSet(relStateKey, string(b))
}

// MarkSessionsRelRun 把一批会话记成"抽过了"（含抽出 0 条的合法结局）。
func (d *DB) MarkSessionsRelRun(sids []string, ts int64) error {
	if len(sids) == 0 {
		return nil
	}
	st := d.RelationState()
	for _, sid := range sids {
		st.Sessions[sid] = ts
	}
	st.BuiltAt = ts
	return d.SaveRelationState(st)
}

// SessionsNeedingRelations 选待抽的会话：有卡（events_n ≥ minEvents）且水位里没有。
//
// 为什么用卡当门槛（与事实层同一个口径）：没有卡的会话连"一句话结论"都没有，
// 让它去抽关系就是让模型从流水账里编关系。
func (d *DB) SessionsNeedingRelations(minEvents, limit int) ([]string, error) {
	st := d.RelationState()
	rows, err := d.R().Query(`SELECT c.session_id FROM cards c
		JOIN sessions s ON s.id = c.session_id
		WHERE c.events_n >= ?1 AND COALESCE(s.deleted_at,0) = 0
		ORDER BY c.built_at DESC`, minEvents)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		if _, done := st.Sessions[sid]; done {
			continue
		}
		out = append(out, sid)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// RelEntityBrief 一个会话里被提到的实体（payload 里的可引用集合）。
type RelEntityBrief struct {
	ID   int64  `json:"id"`
	Kind string `json:"kind"`
	Key  string `json:"key"`
	N    int    `json:"n"` // 本会话里的提及次数（排序用，也给模型一个"重要性"暗示）
}

// SessionRelEntities 这个会话里提到过的实体（按提及次数降序，最多 max 个，0 = 不限）。
//
// 只取 session_id 命中的提及：模型必须引用**同一个会话里出现过**的两端，
// 否则一条边就把两个互不相干的项目接起来了（拒收口径见 ApplyLLMRelations）。
func (d *DB) SessionRelEntities(sid string, max int) ([]RelEntityBrief, error) {
	rows, err := d.R().Query(`SELECT e.id, e.kind, e.key, COUNT(*) n
		FROM entity_mentions m JOIN entities e ON e.id = m.entity_id
		WHERE m.session_id = ?1
		GROUP BY e.id ORDER BY n DESC, e.id LIMIT ?2`, sid, max)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []RelEntityBrief
	for rows.Next() {
		var b RelEntityBrief
		if err := rows.Scan(&b.ID, &b.Kind, &b.Key, &b.N); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// relReject 拒收原因（`ent rel stats` 报分布；每条都要有对应用例）。
const (
	RejNoEvidence   = "no_evidence"   // 缺 evidence
	RejBadEvent     = "bad_event"     // event 不属本会话
	RejBadEntity    = "bad_entity"    // 实体不在本会话列表（或不存在）
	RejBadType      = "bad_type"      // 类型越界
	RejCrossProject = "cross_project" // 两端实体的项目集合不相交
	RejTypeOff      = "type_off"      // 该类型被 MNEMO_REL_TYPES 关掉
	RejSelfLoop     = "self_loop"     // from == to
	RejParse        = "parse"         // 整行不是合法 JSON
)

// LLMRelRow 模型回写的一行（未校验）。
//
// 候选对模式（`--material pairs`）只回 `{"pair":序号,"type":"…"}`：序号由导出文件映射回
// 真实的 (from,to,evidence) —— 模型不碰 id，就编不出一对不存在的实体、也引不了别人的 event。
type LLMRelRow struct {
	Pair     int    `json:"pair"`
	From     int64  `json:"from"`
	To       int64  `json:"to"`
	Type     string `json:"type"`
	Evidence int64  `json:"evidence"`
}

// LLMRelInput 一次回写的输入。
type LLMRelInput struct {
	SessionID string
	Project   string
	Rows      []LLMRelRow
	// EnabledTypes 允许的类型（空 = 全开）；关掉的类型计 type_off。
	EnabledTypes map[string]bool
}

// RelApplyStats 一次回写的账面。
type RelApplyStats struct {
	Accepted int
	Rejected map[string]int
}

// RejectedN 拒收总数。
func (s RelApplyStats) RejectedN() int {
	n := 0
	for _, v := range s.Rejected {
		n += v
	}
	return n
}

// ApplyLLMRelations 校验并写入一个会话的模型关系（source='llm'）。
//
// 五类拒收一条不放过：这些边会出现在 `ent graph` / `ent find --rel` 上，
// 一条凭空接上的边比没有边更糟（它会让人以为"当初就是这么定的"）。
func (d *DB) ApplyLLMRelations(in LLMRelInput) (RelApplyStats, error) {
	st := RelApplyStats{Rejected: map[string]int{}}
	if d.w == nil {
		return st, ErrReadOnly
	}
	rej := func(why string) { st.Rejected[why]++ }

	// 本会话允许的实体 + 每个实体见过的项目（判跨项目）
	entProjects, err := d.sessionEntityProjects(in.SessionID)
	if err != nil {
		return st, err
	}
	allowedEvents, err := d.eventIDSet(in.SessionID)
	if err != nil {
		return st, err
	}
	ts := NowMS()

	tx, err := d.w.Begin()
	if err != nil {
		return st, err
	}
	defer tx.Rollback()
	for _, r := range in.Rows {
		typ := strings.TrimSpace(strings.ToLower(r.Type))
		if !isLLMRelType(typ) {
			rej(RejBadType)
			continue
		}
		if in.EnabledTypes != nil && !in.EnabledTypes[typ] {
			rej(RejTypeOff)
			continue
		}
		if r.From == 0 || r.To == 0 || r.From == r.To {
			rej(RejBadEntity)
			continue
		}
		if r.Evidence == 0 {
			rej(RejNoEvidence)
			continue
		}
		if _, ok := allowedEvents[r.Evidence]; !ok {
			rej(RejBadEvent)
			continue
		}
		ps, okFrom := entProjects[r.From]
		qs, okTo := entProjects[r.To]
		if !okFrom || !okTo {
			rej(RejBadEntity)
			continue
		}
		if !sharesAny(ps, qs) {
			rej(RejCrossProject)
			continue
		}
		if err := upsertRelationSource(tx, r.From, r.To, typ, r.Evidence, in.SessionID, in.Project, ts, "llm"); err != nil {
			return st, err
		}
		st.Accepted++
	}
	if err := tx.Commit(); err != nil {
		return st, err
	}
	return st, nil
}

// sessionEntityProjects 本会话提到过的实体 → 它们各自出现过的项目集合。
func (d *DB) sessionEntityProjects(sid string) (map[int64]map[string]struct{}, error) {
	rows, err := d.R().Query(`SELECT m.entity_id, COALESCE(m.project,'')
		FROM entity_mentions m WHERE m.session_id = ?1`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]map[string]struct{}{}
	for rows.Next() {
		var id int64
		var proj string
		if err := rows.Scan(&id, &proj); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = map[string]struct{}{}
		}
		out[id][proj] = struct{}{}
	}
	return out, rows.Err()
}

// eventIDSet 本会话的 event id 集合（evidence 必须落在里面）。
func (d *DB) eventIDSet(sid string) (map[int64]struct{}, error) {
	rows, err := d.R().Query(`SELECT id FROM events WHERE session_id = ?1`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]struct{}{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

func sharesAny(a, b map[string]struct{}) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for k := range a {
		if _, ok := b[k]; ok {
			return true
		}
	}
	return false
}

func isLLMRelType(t string) bool {
	for _, x := range LLMRelTypes {
		if x == t {
			return true
		}
	}
	return false
}

// upsertRelationSource 幂等写一条边（source 由调用方给：rule | llm）。
func upsertRelationSource(tx *sql.Tx, src, dst int64, kind string, evidence int64,
	sessionID, project string, ts int64, source string) error {
	_, err := tx.Exec(`INSERT INTO relations(src, dst, kind, evidence, session_id, project, source, ts)
		VALUES(?1,?2,?3,?4,?5,?6,?7,?8)
		ON CONFLICT(src, dst, kind, evidence) DO UPDATE SET source = excluded.source`,
		src, dst, kind, evidence, sessionID, project, source, ts)
	return err
}

// RelLLMStats 模型关系的分布（判定门要"分层精度"与"覆盖密度"，两者都从这里出数）。
type RelLLMStats struct {
	Total    int            // source='llm' 的边数
	ByKind   map[string]int // 按类型
	Sessions int            // 出过边的会话数（密度分母用 RelationSessions）
	Pairs    int            // distinct 实体对
}

// LLMRelationStats 模型关系的账面。
func (d *DB) LLMRelationStats() (RelLLMStats, error) {
	st := RelLLMStats{ByKind: map[string]int{}}
	if err := d.R().QueryRow(`SELECT COUNT(*) FROM relations WHERE source = 'llm'`).Scan(&st.Total); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return st, nil
		}
		return st, err
	}
	rows, err := d.R().Query(`SELECT kind, COUNT(*) FROM relations WHERE source='llm' GROUP BY kind`)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			rows.Close()
			return st, err
		}
		st.ByKind[k] = n
	}
	rows.Close()
	_ = d.R().QueryRow(`SELECT COUNT(DISTINCT session_id) FROM relations WHERE source='llm'`).Scan(&st.Sessions)
	_ = d.R().QueryRow(`SELECT COUNT(*) FROM (SELECT DISTINCT src, dst FROM relations WHERE source='llm')`).Scan(&st.Pairs)
	return st, nil
}

// RelReviewRow 抽样评审的一行（判定门用：类型 + 两端 + 证据）。
type RelReviewRow struct {
	ID        int64 // 自然键的哈希（relations 是 WITHOUT ROWID，没有自增 id）
	Kind      string
	FromKind  string
	FromKey   string
	ToKind    string
	ToKey     string
	Evidence  int64
	EvSnippet string
	SessionID string
	Project   string
}

// RelReviewSample 随机抽 n 条模型关系（按 evidence 排序后等距取，避免只看到最早/最晚的）。
func (d *DB) RelReviewSample(n int) ([]RelReviewRow, error) {
	if n <= 0 {
		n = 150
	}
	rows, err := d.R().Query(`SELECT r.src, r.kind, fe.kind, fe.key, te.kind, te.key, r.evidence,
		COALESCE(substr(e.text,1,180),''), r.session_id, COALESCE(r.project,'')
		FROM relations r
		JOIN entities fe ON fe.id = r.src
		JOIN entities te ON te.id = r.dst
		LEFT JOIN events e ON e.id = r.evidence
		WHERE r.source = 'llm'
		ORDER BY r.kind, r.src, r.dst`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []RelReviewRow
	for rows.Next() {
		var r RelReviewRow
		if err := rows.Scan(&r.ID, &r.Kind, &r.FromKind, &r.FromKey, &r.ToKind, &r.ToKey,
			&r.Evidence, &r.EvSnippet, &r.SessionID, &r.Project); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(all) <= n {
		return all, nil
	}
	// 等距抽样（确定性：同一个库同一个 n 抽到的永远是同一批，评审可复现）
	step := float64(len(all)) / float64(n)
	out := make([]RelReviewRow, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, all[int(float64(i)*step)])
	}
	return out, nil
}

// RelTypesFromEnvList 把 "depends_on,runs_on" 解析成开关表（空 = 全开）。
//
// 存在的理由（方案 §3.5 判定门第 4 条）：任一类精度 <50% 时**只关那一类**，
// 而不是整体回滚 —— 四类闭集本来就该能逐个上/下。
func RelTypesFromEnvList(spec string) (map[string]bool, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	out := map[string]bool{}
	var bad []string
	for _, part := range strings.Split(spec, ",") {
		t := strings.TrimSpace(strings.ToLower(part))
		if t == "" {
			continue
		}
		if !isLLMRelType(t) {
			bad = append(bad, t)
			continue
		}
		out[t] = true
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		return nil, fmt.Errorf("未知关系类型：%s（闭集只有 %s）", strings.Join(bad, ", "), strings.Join(LLMRelTypes, " / "))
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// SessionsWithCards 所有"有卡且事件 ≥N"的会话（--redo 用：不管水位、重新导出）。
func (d *DB) SessionsWithCards(minEvents, limit int) ([]string, error) {
	q := `SELECT c.session_id FROM cards c JOIN sessions s ON s.id = c.session_id
		WHERE c.events_n >= ?1 AND COALESCE(s.deleted_at,0) = 0
		ORDER BY c.built_at DESC`
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := d.R().Query(q, minEvents)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		out = append(out, sid)
	}
	return out, rows.Err()
}

// RelationsBacklog 待抽关系的会话数（`llm status` 的口径，与 SessionsNeedingRelations 同源）。
func (d *DB) RelationsBacklog(minEvents int) (int, error) {
	n := 0
	st := d.RelationState()
	rows, err := d.R().Query(`SELECT c.session_id FROM cards c
		JOIN sessions s ON s.id = c.session_id
		WHERE c.events_n >= ?1 AND COALESCE(s.deleted_at,0) = 0`, minEvents)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return 0, err
		}
		if _, done := st.Sessions[sid]; done {
			continue
		}
		n++
	}
	return n, rows.Err()
}

// RelConclusion 一条"结论"（事实）——①-c 的素材单元。
//
// 为什么改用事实当素材：卡片是"这个会话在讲什么"的**摘要**，模型只能从摘要里挑最像关系的写法，
// 于是"相关当依赖""方向反了"两类错原样复现（实测两个模型精度都是 71%，见 §110/§111）。
// 事实是**一句话结论**（"models.json 新增 aiping 源：baseUrl …"），里面天然带关系且可核对。
type RelConclusion struct {
	FactID  int64
	Subject string
	Claim   string
	Events  []int64 // 出处 event id（模型必须引用其中之一）
}

// SessionConclusions 这个会话的结论集（active 事实，最多 max 条）。
//
// 只取 active：superseded/invalid 是"曾经成立"，拿它们连边会连出已经作废的关系。
func (d *DB) SessionConclusions(sid string, max int) ([]RelConclusion, error) {
	if max <= 0 {
		max = 12
	}
	rows, err := d.R().Query(`SELECT id, subject_raw, claim, COALESCE(event_ids,'')
		FROM facts WHERE session_id = ?1 AND state = 'active'
		ORDER BY id LIMIT ?2`, sid, max)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []RelConclusion
	for rows.Next() {
		var c RelConclusion
		var evs string
		if err := rows.Scan(&c.FactID, &c.Subject, &c.Claim, &evs); err != nil {
			return nil, err
		}
		c.Subject = strings.TrimSpace(c.Subject)
		c.Claim = strings.TrimSpace(c.Claim)
		for _, part := range strings.Split(evs, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			var id int64
			if _, err := fmt.Sscanf(part, "%d", &id); err == nil && id > 0 {
				c.Events = append(c.Events, id)
			}
		}
		if c.Claim == "" {
			continue
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
