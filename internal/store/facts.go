package store

import (
	"database/sql"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/project"
)

// Fact 一条事实：`subject` 在当前项目里"是/要/不能"什么。
//
// 与 Note 的分工（schema_v11.sql 顶部有完整说明）：
//   - Note 是"我定了什么"，人写或零模型从结论句抽，靠 project 归属；
//   - Fact 是"当时是什么状态"，由模型从卡片结论段抽，**同 subject 的新事实取代旧的**。
type Fact struct {
	ID           int64  `json:"id"`
	Project      string `json:"project"`
	Subject      string `json:"subject"`     // 归一化主题键（小写、压空白）
	SubjectRaw   string `json:"subject_raw"` // 人看的主题原文
	Claim        string `json:"claim"`       // 一句话事实
	State        string `json:"state"`       // active | superseded | invalid（delete 结局，见 FactOpDelete）
	SessionID    string `json:"session_id,omitempty"`
	EventIDs     string `json:"event_ids,omitempty"`
	SupersededBy int64  `json:"superseded_by,omitempty"`
	BuiltAt      int64  `json:"built_at"`
	Model        string `json:"model,omitempty"`
	// 双时间轴（v12）：ValidAt = 这条事实成立的时间，InvalidAt = 失效时间
	// （0 = 仍然有效）。superseded 只说明"现在不是它"，说不出"它曾经在哪个区间为真"。
	ValidAt   int64 `json:"valid_at"`
	InvalidAt int64 `json:"invalid_at,omitempty"`
}

// FactKey 事实的归并键：归一化 subject（小写 + 压空白 + 去首尾标点）。
//
// 为什么在 Go 侧归一化而不是 SQL：与召回侧同一套 `Normalize`（全角/大小写/空白），
// 两处各写一遍迟早不同键。**只归一到 subject**，claim 不参与 ——
// "同一个主题换个说法"才算同一件事。
func FactKey(subject string) string {
	s := strings.Join(strings.Fields(Normalize(subject)), " ")
	return strings.Trim(s, " \t:：,，.。;；-—")
}

// UpsertFacts 写一批事实，按 (project, subject) 归并：**旧 active 变 superseded**。
//
// 返回 (新增, 被取代, 重复跳过)。重复 = 同 project+subject 且有完全相同的 claim 已是 active。
//
// 为什么不 DELETE 旧条：事实的历史本身就是信息（"这个决定什么时候被改过"），
// reflect 只取 active，但 `fact ls --all` 能看见时间线。
func (d *DB) UpsertFacts(fs []Fact) (added, superseded, dup int, err error) {
	if d.w == nil {
		return 0, 0, 0, ErrReadOnly
	}
	tx, err := d.w.Begin()
	if err != nil {
		return 0, 0, 0, err
	}
	defer tx.Rollback()
	now := NowMS()
	for _, f := range fs {
		// B0：写路径统一过 Normalize（见 notes.go 同一处注释）
		f.Project = project.Normalize(f.Project)
		key := FactKey(f.Subject)
		if key == "" || strings.TrimSpace(f.Claim) == "" {
			continue
		}
		// 同 subject 已有 active 且 claim 一模一样 → 跳过（否则每次重建都会把历史刷成一条条重复）
		same, err := factDupTx(tx, f.Project, key, f.Claim)
		if err != nil {
			return added, superseded, dup, err
		}
		if same {
			dup++
			continue
		}
		n, err := insertFactTx(tx, f, factValidAt(f, now), now)
		if err != nil {
			return added, superseded, dup, err
		}
		superseded += n
		added++
	}
	if err := tx.Commit(); err != nil {
		return added, superseded, dup, err
	}
	return added, superseded, dup, nil
}

// 事实写入的四种结局（ADD / UPDATE / DELETE / NOOP）。
//
// 为什么要有结局而不只是"抽到了就加"：同一个主题在时间里会变（"先定 SQLite"→"改用 PG"→"PG 放弃"），
// 只做 add 的话事实层会不断累积互相矛盾的 active，reflect 拿到三句自相矛盾的话就废了。
const (
	FactOpAdd    = "add"
	FactOpUpdate = "update"
	FactOpDelete = "delete"
	FactOpNoop   = "noop"
)

// FactChange 一次事实写入的意图。
//
// Project 是**作用域**（不是载荷）：update/delete 的目标必须同项目 —— 跨项目改写
// 等于偷偷删别人的记忆，这是最难发现的一类错。
type FactChange struct {
	Project  string
	Op       string // add | update | delete | noop
	Fact     Fact   // add / update 的载荷（update 时 subject/claim 用作新值）
	TargetID int64  // update / delete 指向的既有事实
}

// FactApplyStats 四种结局各自的条数。
//
// Rejected 与 Dropped 分开：Dropped = 数据不可用（目标不存在 / 出问题），
// Rejected = 守卫拦下（典型是"把项目最后一条 active 删掉"）—— 后者要显眼报出来，
// 因为它说明模型在做危险判断，而不是数据脏。
type FactApplyStats struct {
	Added    int `json:"added"`
	Updated  int `json:"updated"`
	Deleted  int `json:"deleted"`
	Noop     int `json:"noop"`
	Dropped  int `json:"dropped"`
	Rejected int `json:"rejected"`
	// Receipts 被判成"过程回执"而丢弃的条数（2026-12-07）。
	// 与 Dropped 分开记：那不是模型没守模板，而是它把"已提交/本次范围"这类
	// 几天后就过期的过程写成了事实 —— 提示词里明令禁止，但实测照样会发生，
	// 所以必须在回写侧零模型拦一道（提示词拦不住的东西不能当已解决）。
	Receipts int `json:"receipts"`
}

// ApplyFactChanges 按四种结局写一批事实变更（单事务、幂等友好）。
//
// delete 不硬删：写 state='invalid' + invalid_at，历史与 "当时是什么状态" 都还在。
// 允许把某个主题删到 0 条 active（"这件事不再成立"本身就是信息）——
// `fact stats`/`doctor` 会把已关闭的主题数报出来，人要复查有入口。
// 硬删只有 `forget session --hard` 与 `fact rm`（人动手）走。
func (d *DB) ApplyFactChanges(cs []FactChange) (FactApplyStats, error) {
	var st FactApplyStats
	if d.w == nil {
		return st, ErrReadOnly
	}
	tx, err := d.w.Begin()
	if err != nil {
		return st, err
	}
	defer tx.Rollback()
	now := NowMS()
	for _, c := range cs {
		op := strings.ToLower(strings.TrimSpace(c.Op))
		if op == "" {
			op = FactOpAdd // 老模板（只有 facts 数组）按 add 处理，别让旧批处理文件报废
		}
		switch op {
		case FactOpAdd:
			f := c.Fact
			// Project 是作用域，以 FactChange.Project 为准：载荷里写了别的项目就是调用方搞错了，
			// 静默按载荷写会把事实塞进不该去的项目（跨项目串味比丢一条难查得多）
			if f.Project != "" && !project.Same(f.Project, c.Project) {
				st.Dropped++
				continue
			}
			f.Project = c.Project
			key := FactKey(f.Subject)
			if key == "" || strings.TrimSpace(f.Claim) == "" {
				st.Dropped++
				continue
			}
			same, err := factDupTx(tx, f.Project, key, f.Claim)
			if err != nil {
				return st, err
			}
			if same {
				st.Noop++ // 同主题同 claim：重复抽取的常态，不该算新增
				continue
			}
			if _, err := insertFactTx(tx, f, factValidAt(f, now), now); err != nil {
				return st, err
			}
			st.Added++
		case FactOpUpdate, FactOpDelete:
			t, err := factTargetTx(tx, c)
			if err == sql.ErrNoRows {
				st.Dropped++
				continue
			}
			if err != nil {
				return st, err
			}
			valid := factValidAt(c.Fact, now)
			if op == FactOpUpdate {
				f := c.Fact
				if strings.TrimSpace(f.Claim) == "" {
					st.Dropped++
					continue
				}
				if strings.TrimSpace(f.Claim) == strings.TrimSpace(t.Claim) {
					st.Noop++ // 换成同句话的 update 是 noop，别白记一条历史
					continue
				}
				// 主题键**和**原文都沿用目标那条：update 是"改这一条"。
				//
				// 只留键、却把 subject_raw 换成模型写的新说法会埋一个坑：键是分组身份，
				// 下次别的会话看到 raw 里的新说法会算出另一个键 → 同一个主题长成两条
				// （2026-11-28 真库实跑就出现过：key=托盘左键双击 / raw=托盘左键行为）。
				f.Project = t.Project
				f.Subject = t.Subject
				f.SubjectRaw = t.SubjectRaw
				if err := markSupersededTx(tx, t.ID, valid); err != nil {
					return st, err
				}
				if _, err := insertFactTx(tx, f, valid, now); err != nil {
					return st, err
				}
				st.Updated++
				continue
			}
			// delete 的守卫只看**项目**会不会被删空，不看主题：
			// 同一个 subject 恒只有一条 active（新说法必取代旧的），若按"主题只剩一条就拒"，
			// delete 就永远执行不到 —— 实测 30 组验收里 8 组"该 delete"全被这道闸拦下，
			// 等于把四种结局悄悄降级成三种。真正的灾难是"这个项目一条事实都不剩"，
			// 那才是事后没人发现的那种（reflect 从此完全空转）。
			n, err := factActiveCountTx(tx, t.Project)
			if err != nil {
				return st, err
			}
			if n <= 1 {
				st.Rejected++
				continue
			}
			if _, err := tx.Exec(`UPDATE facts SET state = 'invalid', invalid_at = ?2 WHERE id = ?1 AND state = 'active'`,
				t.ID, valid); err != nil {
				return st, err
			}
			st.Deleted++
		case FactOpNoop:
			st.Noop++
		default:
			st.Dropped++ // 没守模板（op 拼错），不要静默当成 add
		}
	}
	if err := tx.Commit(); err != nil {
		return st, err
	}
	return st, nil
}

// factTargetTx 取 update/delete 的目标：必须存在、active、且同项目。
//
// 只认 active：改一条已被取代的事实等于把旧账本翻出来重写，区间会互相打架。
func factTargetTx(tx *sql.Tx, c FactChange) (Fact, error) {
	var t Fact
	if c.TargetID == 0 {
		return t, sql.ErrNoRows
	}
	err := tx.QueryRow(`SELECT id, project, subject, subject_raw, claim, state, session_id, event_ids,
		COALESCE(superseded_by,0), built_at, valid_at
		FROM facts WHERE id = ?1 AND state = 'active'`, c.TargetID).
		Scan(&t.ID, &t.Project, &t.Subject, &t.SubjectRaw, &t.Claim, &t.State, &t.SessionID,
			&t.EventIDs, &t.SupersededBy, &t.BuiltAt, &t.ValidAt)
	if err != nil {
		return t, err
	}
	if t.Project != c.Project {
		return t, sql.ErrNoRows
	}
	return t, nil
}

// factActiveCountTx 某项目的 active 事实数（delete 守卫用：不许把项目删空）。
func factActiveCountTx(tx *sql.Tx, project string) (int, error) {
	var n int
	err := tx.QueryRow(`SELECT COUNT(*) FROM facts WHERE project = ?1 AND state = 'active'`, project).Scan(&n)
	return n, err
}

// factDupTx 同 project+subject 是否已有 claim 完全相同的 active。
func factDupTx(tx *sql.Tx, project, key, claim string) (bool, error) {
	var id int64
	err := tx.QueryRow(`SELECT id FROM facts WHERE project = ?1 AND subject = ?2 AND state = 'active' AND claim = ?3`,
		project, key, strings.TrimSpace(claim)).Scan(&id)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// markSupersededTx 把一条事实标成 superseded 并写失效时间。
func markSupersededTx(tx *sql.Tx, id, valid int64) error {
	_, err := tx.Exec(`UPDATE facts SET state = 'superseded', invalid_at = ?2 WHERE id = ?1 AND state = 'active'`, id, valid)
	return err
}

// factValidAt 事实成立时间：没给就回落到构建时间（来源会话的事件时间更好，但历史数据没有）。
func factValidAt(f Fact, now int64) int64 {
	if f.ValidAt != 0 {
		return f.ValidAt
	}
	if f.BuiltAt != 0 {
		return f.BuiltAt
	}
	return now
}

// insertFactTx 插一条 active 事实，并把它同主题的旧 active 全部标 superseded。
//
// 返回被取代的条数。旧的 active 全部失效，并把失效时间写在新事实成立的那一刻 ——
// 这样"三月份时这个决定是什么"才答得出来（区间而不是布尔）。
func insertFactTx(tx *sql.Tx, f Fact, valid, now int64) (int, error) {
	key := FactKey(f.Subject)
	built := f.BuiltAt
	if built == 0 {
		built = now
	}
	raw := strings.TrimSpace(f.SubjectRaw)
	if raw == "" {
		raw = strings.TrimSpace(f.Subject)
	}
	// 补历史的情况：这条事实的成立时间比现有 active **更早**（老会话被晚索引 / 回填历史），
	// 它不该盖掉更新的结论，而应该作为区间插入：
	//   state=superseded、invalid_at=新那条的 valid_at、superseded_by=新那条的 id。
	// 不做这一步的话，"先建库后回填"会把三月份的旧决定写回成当前状态，而且是静默的。
	var newerID, newerValid sql.NullInt64
	err := tx.QueryRow(`SELECT id, COALESCE(valid_at,0) FROM facts
		WHERE project = ?1 AND subject = ?2 AND state = 'active' AND COALESCE(valid_at,0) > ?3
		ORDER BY valid_at DESC LIMIT 1`, f.Project, key, valid).Scan(&newerID, &newerValid)
	if err == nil {
		_, insErr := tx.Exec(`INSERT INTO facts(project, subject, subject_raw, claim, state, session_id, event_ids,
			built_at, model, valid_at, invalid_at, superseded_by)
			VALUES(?1,?2,?3,?4,'superseded',?5,?6,?7,?8,?9,?10,?11)`,
			f.Project, key, raw, strings.TrimSpace(f.Claim), f.SessionID, f.EventIDs, built, f.Model,
			valid, newerValid.Int64, newerID.Int64)
		return 0, insErr
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	res, err := tx.Exec(`UPDATE facts SET state = 'superseded', invalid_at = ?3
		WHERE project = ?1 AND subject = ?2 AND state = 'active'`,
		f.Project, key, valid)
	if err != nil {
		return 0, err
	}
	superseded := 0
	if n, _ := res.RowsAffected(); n > 0 {
		superseded = int(n)
	}
	// subject_raw 空就退回归一化前的 subject：调用方忘填时不该把主题丢成空串
	// （reflect 靠它算重合度；实测漏填会让事实层一条都挑不出来，而且是静默的）
	r, err := tx.Exec(`INSERT INTO facts(project, subject, subject_raw, claim, state, session_id, event_ids, built_at, model, valid_at)
		VALUES(?1,?2,?3,?4,'active',?5,?6,?7,?8,?9)`,
		f.Project, key, raw, strings.TrimSpace(f.Claim), f.SessionID, f.EventIDs, built, f.Model, valid)
	if err != nil {
		return superseded, err
	}
	if id, err := r.LastInsertId(); err == nil {
		// superseded_by 指回新条：查"这条被谁取代"时不用再猜时间顺序
		if _, err := tx.Exec(`UPDATE facts SET superseded_by = ?1 WHERE project = ?2 AND subject = ?3
			AND state = 'superseded' AND superseded_by IS NULL`, id, f.Project, key); err != nil {
			return superseded, err
		}
	}
	return superseded, nil
}

// ListFacts 列事实（project 空 = 全部；state 空 = 只取 active；state="all" = 全取）。
//
// state 的取值：active（现在为真）/ superseded（被新说法取代）/ invalid（模型判定不再成立）。
// 后两者都只是历史：召回与 reflect 只读 active。
func (d *DB) ListFacts(project, state string, limit int) ([]Fact, error) {
	if limit <= 0 {
		limit = 200
	}
	// 过滤参数也过一遍 Normalize：用户手打 `--project /Users/.../mnemo` 与 `mnemo` 都该命中
	// （存储侧已经归一，读侧不归一会让"同一个项目两种写法"在 CLI 上表现成两种结果）。
	project = normProject(project)
	where := "WHERE (?1 = '' OR project = ?1)"
	args := []any{project}
	switch state {
	case "", "active":
		where += " AND state = 'active'"
	case "all":
	default:
		where += " AND state = ?2"
		args = append(args, state)
	}
	args = append(args, limit)
	rows, err := d.R().Query(`SELECT id, project, subject, subject_raw, claim, state,
		COALESCE(session_id,''), event_ids, COALESCE(superseded_by,0), built_at, model,
		COALESCE(valid_at,0), COALESCE(invalid_at,0)
		FROM facts `+where+` ORDER BY built_at DESC LIMIT ?`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Fact
	for rows.Next() {
		var f Fact
		if err := rows.Scan(&f.ID, &f.Project, &f.Subject, &f.SubjectRaw, &f.Claim, &f.State,
			&f.SessionID, &f.EventIDs, &f.SupersededBy, &f.BuiltAt, &f.Model,
			&f.ValidAt, &f.InvalidAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListFactsAt 某个时刻（ms）为真的事实：valid_at <= at 且（invalid_at = 0 或 invalid_at > at）。
//
// 这是双时间轴的用途本身：「当时是什么状态」不该只看现在的 active。
// at = 0 等于"现在"（交给 ListFacts）。
func (d *DB) ListFactsAt(project string, at int64, limit int) ([]Fact, error) {
	if at <= 0 {
		return d.ListFacts(project, "", limit)
	}
	if limit <= 0 {
		limit = 200
	}
	rows, err := d.R().Query(`SELECT id, project, subject, subject_raw, claim, state,
		COALESCE(session_id,''), event_ids, COALESCE(superseded_by,0), built_at, model,
		COALESCE(valid_at,0), COALESCE(invalid_at,0)
		FROM facts
		WHERE (?1 = '' OR project = ?1) AND COALESCE(valid_at,0) <= ?2
		  AND (COALESCE(invalid_at,0) = 0 OR COALESCE(invalid_at,0) > ?2)
		ORDER BY valid_at DESC LIMIT ?3`, project, at, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Fact
	for rows.Next() {
		var f Fact
		if err := rows.Scan(&f.ID, &f.Project, &f.Subject, &f.SubjectRaw, &f.Claim, &f.State,
			&f.SessionID, &f.EventIDs, &f.SupersededBy, &f.BuiltAt, &f.Model,
			&f.ValidAt, &f.InvalidAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ActiveFacts 全部 active 事实（reflect 的证据源；一个库通常几十到几百条）。
func (d *DB) ActiveFacts(project string) ([]Fact, error) {
	return d.ListFacts(project, "", 5000)
}

// DeleteFact 删一条（人纠正错误事实用）。
func (d *DB) DeleteFact(id int64) (bool, error) {
	if d.w == nil {
		return false, ErrReadOnly
	}
	res, err := d.w.Exec(`DELETE FROM facts WHERE id = ?1`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteFactsOfSession 删掉某个会话产出的全部事实（`forget session --hard` 级联）。
func (d *DB) DeleteFactsOfSession(sid string) (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	res, err := d.w.Exec(`DELETE FROM facts WHERE session_id = ?1`, sid)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// FactStats 事实层覆盖：总数 / active / 有事实的会话数。
func (d *DB) FactStats() (total, active, sessions int, err error) {
	err = d.R().QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN state='active' THEN 1 ELSE 0 END),0),
		COUNT(DISTINCT session_id) FROM facts`).Scan(&total, &active, &sessions)
	return total, active, sessions, err
}

// ClosedSubjects 已经"关闭"的主题数：历史里有它、但一条 active 都没有。
//
// 这是 delete 结局的可见性出口：允许模型把主题判死（不再成立），但这件事必须看得见 ——
// 主题悄悄消失是记忆层最典型的静默失效。
func (d *DB) ClosedSubjects() (int, error) {
	var n int
	err := d.R().QueryRow(`SELECT COUNT(*) FROM (
		SELECT project, subject FROM facts
		GROUP BY project, subject
		HAVING SUM(CASE WHEN state = 'active' THEN 1 ELSE 0 END) = 0)`).Scan(&n)
	return n, err
}

// FactByID 取一条事实（没有返回 sql.ErrNoRows）。
func (d *DB) FactByID(id int64) (Fact, error) {
	var f Fact
	err := d.R().QueryRow(`SELECT id, project, subject, subject_raw, claim, state,
		COALESCE(session_id,''), event_ids, COALESCE(superseded_by,0), built_at, model,
		COALESCE(valid_at,0), COALESCE(invalid_at,0)
		FROM facts WHERE id = ?1`, id).
		Scan(&f.ID, &f.Project, &f.Subject, &f.SubjectRaw, &f.Claim, &f.State,
			&f.SessionID, &f.EventIDs, &f.SupersededBy, &f.BuiltAt, &f.Model, &f.ValidAt, &f.InvalidAt)
	return f, err
}

// EventText 取一条事件的**完整**文本：内联的那部分 + 外置 blob（若有）。
//
// 为什么要拼：ingest 只把前 2 KB 内联进 events.text，超出部分进 event_blobs
// （zstd）。`fact show` 要显示"这句话出自哪段原文"，只看内联会截断。
func (d *DB) EventText(id int64) (string, error) {
	var inline string
	err := d.R().QueryRow(`SELECT COALESCE(text,'') FROM events WHERE id = ?1`, id).Scan(&inline)
	if err != nil {
		return "", err
	}
	blob, berr := d.BlobText(id)
	if berr != nil {
		return inline, nil // 没有外置部分就是完整文本
	}
	if strings.HasPrefix(blob, inline) {
		return blob, nil // blob 存的是全文（含内联那一段）
	}
	return strings.TrimSpace(inline + "\n" + blob), nil
}

// SetFactEventIDs 改一条事实的出处列表（`fact reindex` 用：纯本地重算，不动 claim）。
func (d *DB) SetFactEventIDs(id int64, eventIDs string) error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`UPDATE facts SET event_ids = ?2 WHERE id = ?1`, id, eventIDs)
	return err
}

// EventRef 一条事件的 id + 文本（事实层做出处匹配用）。
type EventRef struct {
	ID   int64
	Text string
}

// SessionTurns 一个会话里 assistant 的 turn 文本（按 turn_idx 倒序，最多 limit 条）。
//
// 给 `fact reindex` 用：事实的 claim 可能概括的是**素材候选句之外**的某一轮
// （CardCandidates 只看末尾 12 条、最多 8 句），所以只拿候选句匹配会大面积对不上。
func (d *DB) SessionTurns(sid string, limit int) ([]EventRef, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := d.R().Query(`SELECT id, CAST(substr(CAST(text AS BLOB),1,2000) AS TEXT)
		FROM events WHERE session_id = ?1 AND role = 'assistant' AND kind = 'turn' AND length(text) > 8
		ORDER BY turn_idx DESC LIMIT ?2`, sid, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventRef
	for rows.Next() {
		var e EventRef
		if err := rows.Scan(&e.ID, &e.Text); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SessionsWithoutFacts 有卡（素材够）但事实层还没跑过的会话数。
//
// 给 maintain 报缺口用：事实层与 doc2query / deep cache 一样要跑模型，**维护里不能自动调**
// （"用户在用就在花钱"），能做的是把"还差多少"写出来 —— 否则这一层悄悄停在装库那天。
func (d *DB) SessionsWithoutFacts(minEvents int) (int, error) {
	var n int
	// 口径必须与 `fact build --export` 的挑会话逻辑一致：**跑过就算**（facts_at > 0），
	// 而不是"有没有事实" —— 抽出 0 条也是合法结局，按"有没有事实"数会让那些会话永远待处理。
	// deleted_at 兜住软删的会话（它们不该再让人花钱重抽）。
	err := d.R().QueryRow(`SELECT COUNT(*) FROM cards c
		JOIN sessions s ON s.id = c.session_id
		WHERE c.events_n >= ?1
		  AND COALESCE(s.facts_at, 0) = 0
		  AND COALESCE(s.deleted_at, 0) = 0
		  AND NOT EXISTS (SELECT 1 FROM facts f WHERE f.session_id = c.session_id)`, minEvents).Scan(&n)
	return n, err
}

// SessionHasFacts 这个会话是否已经产出过事实。
func (d *DB) SessionHasFacts(sid string) (bool, error) {
	var n int
	err := d.R().QueryRow(`SELECT COUNT(*) FROM facts WHERE session_id = ?1`, sid).Scan(&n)
	return n > 0, err
}

// SessionFactsRun 事实层是否**跑过**这个会话（含"抽出 0 条"那种）。
//
// 与 SessionHasFacts 的区别是队列语义：0 条产出也是合法结局，若按"有没有事实"挑会话，
// 那些空会话永远待在待处理里 —— `--limit 1` 的批处理会每轮挑同一个，队列纹丝不动
// （2026-11-29 真库回填：293 轮里 276 轮是同一个空会话，pending 384 → 367 就停住了）。
func (d *DB) SessionFactsRun(sid string) (bool, error) {
	var at int64
	err := d.R().QueryRow(`SELECT COALESCE(facts_at,0) FROM sessions WHERE id = ?1`, sid).Scan(&at)
	if err != nil {
		return false, err
	}
	return at > 0, nil
}

// MarkSessionFactsRun 记下"事实层跑过这个会话"（import 侧对每个拿到合法回执的会话都调一次）。
func (d *DB) MarkSessionFactsRun(sid string, at int64) error {
	if d.w == nil {
		return ErrReadOnly
	}
	if at == 0 {
		at = NowMS()
	}
	_, err := d.w.Exec(`UPDATE sessions SET facts_at = ?2 WHERE id = ?1`, sid, at)
	return err
}

// EventTS 一条事件的时间戳（事实的 valid_at 取它：出处的时刻才是"何时开始为真"）。
//
// 为什么不让 valid_at 回落到"回写这一刻"：老会话被晚索引（回填历史）时，
// 用回写时间会让 2026-03 的决定带着 2026-11 的成立时间，双时间轴直接失真。
func (d *DB) EventTS(id int64) (int64, error) {
	var ts int64
	err := d.R().QueryRow(`SELECT ts FROM events WHERE id = ?1`, id).Scan(&ts)
	return ts, err
}

// SessionStartedAt 会话开始时间（事件时间拿不到时的次选）。
func (d *DB) SessionStartedAt(sid string) (int64, error) {
	var ts int64
	err := d.R().QueryRow(`SELECT COALESCE(started_at,0) FROM sessions WHERE id = ?1`, sid).Scan(&ts)
	return ts, err
}

// ActiveFactsOfSessions 这些会话各自产出的 active 事实（R1b：只给"已命中会话"补结论行）。
//
// 按会话取而不是按相似度取，是有意的：R1 的教训是"用语义把别处的结论捞进来"会带进错会话的
// 错结论（12/58 真值 vs 39/58 错会话）。限定在**已经被召回命中的会话**里，错误面就缩小到
// "这条会话自己的结论说错了" —— 那是事实抽取质量问题，不是召回问题。
func (d *DB) ActiveFactsOfSessions(sids []string) (map[string][]Fact, error) {
	out := make(map[string][]Fact, len(sids))
	if len(sids) == 0 {
		return out, nil
	}
	q := `SELECT id, COALESCE(project,''), COALESCE(subject,''), COALESCE(subject_raw,''), claim,
		COALESCE(state,''), session_id, COALESCE(built_at,0), COALESCE(event_ids,'')
		FROM facts WHERE state = 'active' AND session_id IN (` + placeholdersN(len(sids)) + `)
		ORDER BY id`
	args := make([]any, len(sids))
	for i, s := range sids {
		args[i] = s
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
		out[f.SessionID] = append(out[f.SessionID], f)
	}
	return out, rows.Err()
}

// FactsOfSessionsAt 这些会话在某个时刻（ms）为真的事实（P5 as-of 口径）。
//
// 与 ListFactsAt 同一条时间轴：valid_at <= at 且（invalid_at = 0 或 invalid_at > at）——
// 口径必须一致，否则 `fact ls --at` 与 `recall --as-of` 会给出两套答案。
// 不限制 state：双时间轴回答的是"那一刻什么为真"，与现在是不是 active 无关。
func (d *DB) FactsOfSessionsAt(sids []string, at int64) (map[string][]Fact, error) {
	out := make(map[string][]Fact, len(sids))
	if len(sids) == 0 {
		return out, nil
	}
	q := `SELECT id, COALESCE(project,''), COALESCE(subject,''), COALESCE(subject_raw,''), claim,
		COALESCE(state,''), session_id, COALESCE(built_at,0), COALESCE(event_ids,''),
		COALESCE(valid_at,0), COALESCE(invalid_at,0)
		FROM facts
		WHERE session_id IN (` + placeholdersN(len(sids)) + `)
		  AND COALESCE(valid_at,0) <= ? AND (COALESCE(invalid_at,0) = 0 OR COALESCE(invalid_at,0) > ?)
		ORDER BY id`
	args := make([]any, 0, len(sids)+2)
	for _, s := range sids {
		args = append(args, s)
	}
	args = append(args, at, at)
	rows, err := d.R().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f Fact
		if err := rows.Scan(&f.ID, &f.Project, &f.Subject, &f.SubjectRaw, &f.Claim, &f.State,
			&f.SessionID, &f.BuiltAt, &f.EventIDs, &f.ValidAt, &f.InvalidAt); err != nil {
			return nil, err
		}
		out[f.SessionID] = append(out[f.SessionID], f)
	}
	return out, rows.Err()
}
