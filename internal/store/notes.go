package store

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/project"
)

// 显式记忆（notes）：人写 / 模型提议的短文本。
//
// 与 events 的分工：events 是"发生过什么"（原文，靠 FTS 找），notes 是"定下了什么"
// （一句结论，密度高、通常不带上下文）。这类笔记型会话值得单独一条通道，
// 型语料 —— 这类内容在 events 里根本不存在，检索侧再调也捞不出来。
//
// 召回侧的约定（见 internal/retrieve/notes.go）：
//   - 只召回 state='accepted' 且未被取代（superseded_by IS NULL）的笔记；
//   - 笔记以伪会话 ID `note:<id>` 参与会话级排序，渲染成一行"笔记"结果。
type Note struct {
	ID      int64  `json:"id"`
	Project string `json:"project"`
	Scope   string `json:"scope"`
	Kind    string `json:"kind"`
	State   string `json:"state"`
	Text    string `json:"text"`
	Tags    string `json:"tags,omitempty"`
	Pinned  bool   `json:"pinned,omitempty"`
	// PrevText 改写前的正文（note refine 之后才有值；review 用它显示 diff）。
	PrevText      string `json:"prev_text,omitempty"`
	SourceSession string `json:"source_session,omitempty"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
	SupersededBy  int64  `json:"superseded_by,omitempty"`
	// Quote 来源引文（逐字，≤200 rune）。为什么存它而不是只存 session id：
	// 没有引文，机器无法判断"这条结论是不是从那句话抽歪的" —— 那是错误记忆里最难发现的一类。
	Quote string `json:"quote,omitempty"`
	// VerifiedAt 上次核验通过的时间（0 = 未核验）。召回侧将来要靠它判"这条结论多久没核对过"。
	VerifiedAt int64 `json:"verified_at,omitempty"`
	// SourceForeign 来源会话在**别的机器**上（跨机同步来的结论）。
	//
	// 为什么必须是显式位而不是"会话查不到就当没来源"：`sync` 只搬结论层、不搬 transcript，
	// 于是对面那条笔记在本机看起来跟"被人 forget 掉的结论"一模一样 —— 前者该照常参与召回，
	// 后者该被淘汰。分不清这两件事，`note verify` 会把对端记忆全报成 orphan，
	// 而 orphan 降权一旦开（MNEMO_NOTE_ORPHAN_W=0）会把整批对端记忆静默打死。
	SourceForeign bool `json:"source_foreign,omitempty"`
	// Importance 0~1（v12，零模型规则算：kind 权重 + 人工编辑加成）。
	// 只当**同分时的次序**用，不改变主分数 —— 它没有经过评测，不该有排序话语权。
	Importance float64 `json:"importance,omitempty"`
}

// NoteMaxBytes 单条笔记的正文上限（导入时按它截断）。
// 笔记是"一句结论"，不是文档：实测那批最长 2.3 KB，超过 8 KB 的多半是从会话里误抽的整段。
const NoteMaxBytes = 8 << 10

// NoteKinds 合法的 kind（与 schema.sql 的注释一致）。
var NoteKinds = []string{"decision", "convention", "gotcha", "rejected", "todo", "fact"}

// NoteStates 合法的 state。
// NoteStates 笔记的合法状态。
//
// provisional 是"机器认为对、但人还没看过"的一档（权重减半参与召回）：
// 全自动的系统里没有它，就只能二选一——要么人工确认（零介入就破了），
// 要么直接 accepted（错误结论污染召回）。
var NoteStates = []string{"accepted", "provisional", "rejected", "superseded", "pending"}

// ValidNoteKind 校验 kind。
func ValidNoteKind(s string) bool { return contains(NoteKinds, s) }

// ValidNoteState 校验 state。
func ValidNoteState(s string) bool { return contains(NoteStates, s) }

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// NoteBigram 笔记的 bigram 预切（写路径与回填共用，必须与查询侧同一套归一化）。
func NoteBigram(text string) string { return Bigrams(Normalize(text)) }

// AddNote 写入一条笔记，返回 id。
//
// 空文本直接报错：notes_fts 与 notes_cjk 是 external content 表，插一条空行只会让
// 触发器塞进两个空 postings，召回侧还得额外挡（events 那边已经踩过空文本串号的坑）。
func (d *DB) AddNote(n Note) (int64, error) {
	if d.w == nil {
		// 只读句柄（MCP 常驻进程就是这么开的）直接调写方法会 nil 解引用 panic ——
		// 常驻进程里 panic 等于整条记忆服务掉线，所以这里必须显式报错。
		return 0, ErrReadOnly
	}
	text := strings.TrimSpace(n.Text)
	if text == "" {
		return 0, fmt.Errorf("笔记文本不能为空")
	}
	if n.Project == "" {
		n.Project = "*"
	}
	// B0（v14）：写路径统一过 Normalize。
	//
	// 为什么在这里而不是各个调用方：这道口子以前**没接上**（`project.Normalize` 只被
	// timeline / synth rules / mcp / cluster 四处用），于是 notes/facts/cards 存的是裸路径，
	// 而比较侧是精确匹配 —— `--project mnemo` 匹配不到存着 `/Users/.../mnemo` 的那 60 条笔记，
	// 项目偏向静默失效。单一入口 + 一条用例，比修四个调用方可靠。
	//
	// **例外：`scope='repo'` 不归一**。仓库内记忆（`.mnemo/memory.jsonl`）的 project 存的是
	// 仓库根的**绝对路径**，它同时是"这条结论属于哪个仓库"的定位键（note.go 里 `project = repoRoot`）；
	// 归一成目录名会让两个同名仓库的仓库记忆混成一份。
	if n.Scope != "repo" {
		n.Project = project.Normalize(n.Project)
	}
	if n.Project == "" {
		n.Project = "*"
	}
	if n.Scope == "" {
		n.Scope = "local"
	}
	if n.State == "" {
		n.State = "accepted"
	}
	// 来源会话归一成完整 id：`--session 01a0004f` 这种短写法在库里是主流之一（手敲得动），
	// 而核验侧（`note verify` / 引文比对）按完整 id 查 —— 不归一就是一批假 orphan。
	if n.SourceSession != "" {
		if full, ok := d.ResolveSessionID(n.SourceSession); ok {
			n.SourceSession = full
		}
	}
	now := NowMS()
	tx, err := d.w.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO notes(project, scope, kind, state, text, text_bigram, tags_json,
		pinned, source_session, quote, verified_at, source_foreign, created_at, updated_at)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, NULLIF(?7,''), ?8, NULLIF(?9,''), ?10, ?11, ?12, ?13, ?13)`,
		n.Project, n.Scope, n.Kind, n.State, text, NoteBigram(text), n.Tags, boolInt(n.Pinned), n.SourceSession,
		QuoteTrim(n.Quote), n.VerifiedAt, boolInt(n.SourceForeign), now)
	if err != nil {
		return 0, err
	}
	// 墓碑作废：人又在本地把同一条结论写回来了。导入侧的「不复活」判断在 AddNote 之前
	// （先查墓碑再决定要不要调 AddNote），所以这里只清本地墓碑——
	// 不让「活笔记 + 同认领键墓碑」这个矛盾态留在库里（下一次 export 会把两者一起发出去）。
	if ok, herr := hasSyncTombstones(tx); herr != nil {
		return 0, herr
	} else if ok {
		if _, err := tx.Exec(`DELETE FROM sync_tombstones WHERE project = ?1 AND kind = ?2 AND text_hash = ?3`,
			n.Project, n.Kind, TombstoneTextHash(text)); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// NotePatch 局部更新（nil / 空串 = 不改该字段）。
type NotePatch struct {
	Text    string
	Kind    string
	State   string
	Project string
	// Pinned / SupersededBy 用指针：0 与 nil 意思不同（"取消置顶" vs "不改"）。
	Pinned       *bool
	SupersededBy *int64
	// Quote 用指针：空串是"清掉引文"，nil 是"不改"（与 Pinned 同一套语义）。
	Quote      *string
	VerifiedAt *int64
}

// UpdateNote 改一条笔记。改 text 时重算 bigram（两张 FTS 由触发器同步）。
//
// `SupersededBy=id` 会顺手把 state 设成 superseded —— 被取代的结论不该再被召回，
// 两个字段分开改很容易只改一半（库里就会留一批"被取代但仍然是 accepted"的笔记）。
func (d *DB) UpdateNote(id int64, p NotePatch) (bool, error) {
	if d.w == nil {
		return false, ErrReadOnly
	}
	sets := []string{"updated_at = ?"}
	args := []any{NowMS()}
	if strings.TrimSpace(p.Text) != "" {
		text := strings.TrimSpace(p.Text)
		// 改正文时把旧正文留一版：改写（note refine）之后 review 要能看出改了什么。
		// 只留一版：笔记是一句结论，历史价值低于页的 page_revisions。
		sets = append(sets, "text = ?", "text_bigram = ?", "prev_text = text")
		args = append(args, text, NoteBigram(text))
	}
	for _, f := range []struct {
		col string
		val string
	}{{"kind", p.Kind}, {"state", p.State}, {"project", p.Project}} {
		if f.val == "" {
			continue
		}
		sets = append(sets, f.col+" = ?")
		args = append(args, f.val)
	}
	if p.Pinned != nil {
		sets = append(sets, "pinned = ?")
		args = append(args, boolInt(*p.Pinned))
	}
	if p.Quote != nil {
		sets = append(sets, "quote = ?")
		args = append(args, QuoteTrim(*p.Quote))
	}
	if p.VerifiedAt != nil {
		sets = append(sets, "verified_at = ?")
		args = append(args, *p.VerifiedAt)
	}
	if p.SupersededBy != nil {
		n := *p.SupersededBy
		sets = append(sets, "superseded_by = ?")
		if n > 0 {
			args = append(args, n)
			sets = append(sets, "state = ?")
			args = append(args, "superseded")
		} else {
			args = append(args, nil)
		}
	}
	args = append(args, id)
	res, err := d.w.Exec(`UPDATE notes SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return n > 0, err
	}
	// v15 失效传播：结论被作废（rejected / superseded）时，以它为一端的声明边不再进召回。
	// 放在这里而不是各个 CLI 里：state 的入口有四五个（note state / edit --superseded-by /
	// accept / reject / MCP），漏一个就会留一批“指向作废结论”的活边。
	if p.State == "rejected" || p.State == "superseded" || (p.SupersededBy != nil && *p.SupersededBy > 0) {
		if _, err := d.StaleNoteRels(id); err != nil {
			return true, fmt.Errorf("更新成功，但失效关系传播失败: %w", err)
		}
	}
	return n > 0, nil
}

// noteCols notes 表在 Go 侧要读的全部列（顺序 = scanNote 的顺序）。
// 为什么抽常量：v18 加 quote/verified_at 时有两处 SELECT 各写一遍列清单，
// 漏改一处的表现是"某条路径读出来永远是空"——抽成一份就不可能漂移。
const noteCols = `id, project, scope, kind, state, text, COALESCE(tags_json,''), pinned,
	COALESCE(prev_text,''), COALESCE(source_session,''), created_at, updated_at, COALESCE(superseded_by,0),
	COALESCE(importance,0), COALESCE(quote,''), COALESCE(verified_at,0), COALESCE(source_foreign,0)`

// ListNotesAt 某一时刻**当时生效**的笔记（双时间轴：`note ls --at 2026-11`）。
//
// 判据：那时已经创建、且没有被"那时之后"的结论取代、且不是"那时之后"才被拒的。
// 与 facts 的 valid_at/invalid_at 同一套思路 —— 只是笔记的失效时刻记在取代者的 updated_at 上
// （`superseded_by` 是后加的字段，没有单独的 invalid_at 列）。
func (d *DB) ListNotesAt(at int64, project, kind string, limit int) ([]Note, error) {
	if limit <= 0 {
		limit = 100
	}
	// 列清单是裸列名，JOIN 时必须带上前缀（否则 id/state 两边都有 → ambiguous），
	// 所以这里单独维护一份带 n. 前缀的（字段改了就跟着改，测试会抓到漏项）。
	q := `SELECT n.id, n.project, n.scope, n.kind, n.state, n.text, COALESCE(n.tags_json,''), n.pinned,
		COALESCE(n.prev_text,''), COALESCE(n.source_session,''), n.created_at, n.updated_at,
		COALESCE(n.superseded_by,0), COALESCE(n.importance,0), COALESCE(n.quote,''), COALESCE(n.verified_at,0),
		COALESCE(n.source_foreign,0)
		FROM notes n
		LEFT JOIN notes s ON s.id = n.superseded_by
		WHERE n.created_at <= ?1
		  AND (n.superseded_by IS NULL OR COALESCE(s.updated_at, 0) > ?1)
		  AND (n.state <> 'rejected' OR n.updated_at > ?1)
		  AND (?2 = '' OR n.project = ?2) AND (?3 = '' OR n.kind = ?3)
		ORDER BY n.updated_at DESC, n.id DESC LIMIT ?4`
	return d.scanNotes(q, at, normProject(project), kind, limit)
}

// scanNotes 跑一条按 noteCols 取列的查询（参数顺序由调用方决定）。
func (d *DB) scanNotes(q string, args ...any) ([]Note, error) {
	rows, err := d.r[0].Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Note
	for rows.Next() {
		var n Note
		var pinned, sf int
		if err := rows.Scan(&n.ID, &n.Project, &n.Scope, &n.Kind, &n.State, &n.Text, &n.Tags, &pinned,
			&n.PrevText, &n.SourceSession, &n.CreatedAt, &n.UpdatedAt, &n.SupersededBy, &n.Importance,
			&n.Quote, &n.VerifiedAt, &sf); err != nil {
			return nil, err
		}
		n.Pinned = pinned == 1
		n.SourceForeign = sf == 1
		out = append(out, n)
	}
	return out, rows.Err()
}

// ListNotes 按项目/类型/状态列出笔记（空串 = 不过滤）。
func (d *DB) ListNotes(project, kind, state string, limit int) ([]Note, error) {
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT ` + noteCols + ` FROM notes WHERE (?1 = '' OR project = ?1) AND (?2 = '' OR kind = ?2) AND (?3 = '' OR state = ?3)
		ORDER BY updated_at DESC, id DESC LIMIT ?4`
	// 过滤参数归一（见 ListFacts 同一处注释）；scope='repo' 的笔记存的是仓库绝对路径，
	// 用目录名筛选时匹配不到，这是设计使然（仓库记忆按仓库文件走，不按项目名筛）。
	rows, err := d.r[0].Query(q, normProject(project), kind, state, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Note
	for rows.Next() {
		var n Note
		var pinned, sf int
		if err := rows.Scan(&n.ID, &n.Project, &n.Scope, &n.Kind, &n.State, &n.Text, &n.Tags, &pinned,
			&n.PrevText, &n.SourceSession, &n.CreatedAt, &n.UpdatedAt, &n.SupersededBy, &n.Importance,
			&n.Quote, &n.VerifiedAt, &sf); err != nil {
			return nil, err
		}
		n.Pinned = pinned == 1
		n.SourceForeign = sf == 1
		out = append(out, n)
	}
	return out, rows.Err()
}

// DeleteNote 硬删一条笔记，返回是否存在。笔记是人工资产，删了就是删了（不写墓碑）。
//
// P5①（2026-12-31）：但「删了就是删了」跨机同步做不到 —— sync 只增不删，A 删掉的结论
// 下一次从 C 导回来就复活了。所以硬删的同时往 `sync_tombstones` 写一行（认领键
// project/kind/正文 hash + 删除时间）：export 带出去，对端 import 见到它就删本地同条、
// 后续同认领键的笔记也不再新增（不复活、不新增）。
func (d *DB) DeleteNote(id int64) (bool, error) {
	if d.w == nil {
		return false, ErrReadOnly
	}
	// 认领键要在删之前读出来（删完就查不到了）。
	var project, kind, text string
	err := d.w.QueryRow(`SELECT project, kind, text FROM notes WHERE id = ?1`, id).Scan(&project, &kind, &text)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := d.ensureSyncTombstones(); err != nil {
		return false, err
	}
	tx, err := d.w.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM notes WHERE id = ?1`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return n > 0, err
	}
	// 墓碑行：删除时间只进不退（旧墓碑不把新的推回去；同认领键重删就刷新成最新）。
	if _, err := tx.Exec(`INSERT INTO sync_tombstones(project, kind, text, text_hash, deleted_at)
		VALUES (?1, ?2, ?3, ?4, ?5)
		ON CONFLICT(project, kind, text_hash) DO UPDATE SET
			text = excluded.text,
			deleted_at = MAX(sync_tombstones.deleted_at, excluded.deleted_at)`,
		project, kind, text, TombstoneTextHash(text), NowMS()); err != nil {
		return false, err
	}
	// 硬删留不下 superded_by 这种“作废痕迹”，但声明边要留住（关系本身是历史）。
	// 标 stale 而不是删：悬空边保留审计，召回侧靠 stale 过滤。
	if _, err := tx.Exec(`UPDATE note_links SET stale = 1 WHERE (src = ?1 OR dst = ?1) AND origin = 'declared'`, id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// NotesByIDs 批量取笔记（召回侧 hydrate 用）。
func (d *DB) NotesByIDs(ids []int64) (map[int64]Note, error) {
	out := make(map[int64]Note, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	q := fmt.Sprintf(`SELECT `+noteCols+` FROM notes WHERE id IN (%s)`, placeholdersN(len(ids)))
	rows, err := d.r[0].Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n Note
		var pinned, sf int
		if err := rows.Scan(&n.ID, &n.Project, &n.Scope, &n.Kind, &n.State, &n.Text, &n.Tags, &pinned,
			&n.PrevText, &n.SourceSession, &n.CreatedAt, &n.UpdatedAt, &n.SupersededBy, &n.Importance,
			&n.Quote, &n.VerifiedAt, &sf); err != nil {
			return nil, err
		}
		n.Pinned = pinned == 1
		n.SourceForeign = sf == 1
		out[n.ID] = n
	}
	return out, rows.Err()
}

// NoteByID 取一条笔记（没有返回 nil, nil —— 调用方本来就要处理"查不到"）。
func (d *DB) NoteByID(id int64) (*Note, error) {
	m, err := d.NotesByIDs([]int64{id})
	if err != nil {
		return nil, err
	}
	if n, ok := m[id]; ok {
		return &n, nil
	}
	return nil, nil
}

// ReindexNotes 重算全部笔记的 bigram（手工 SQL 改过 text、或从备份搬回来之后用）。
// 返回处理的条数。
func (d *DB) ReindexNotes() (int, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	return reindexNotes(d.w)
}

func reindexNotes(db *sql.DB) (int, error) {
	rows, err := db.Query(`SELECT id, text FROM notes`)
	if err != nil {
		return 0, err
	}
	type kv struct {
		id   int64
		text string
	}
	var all []kv
	for rows.Next() {
		var x kv
		if err := rows.Scan(&x.id, &x.text); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, x := range all {
		// 走 UPDATE 触发 notes_au，两张 FTS 自动同步
		if _, err := db.Exec(`UPDATE notes SET text_bigram = ?1 WHERE id = ?2`, NoteBigram(x.text), x.id); err != nil {
			return 0, err
		}
	}
	return len(all), nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func placeholdersN(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// NotesHealth 笔记层的体检结果（doctor 用）。
type NotesHealth struct {
	Total      int64
	Accepted   int64
	Pending    int64
	Superseded int64
	// NoBigram text_bigram 为空的条数。写入口与迁移回填都会填它，
	// 所以 >0 只可能是"手工 SQL 插入 / 从备份搬回来"——那就是需要 note reindex 的信号。
	NoBigram int64
	// FTSDesync 与内容表不一致的 FTS 表名（external content 表被绕过触发器改过）。
	FTSDesync []string
	// FTSUnchecked 只读连接上没法做一致性检查（FTS5 的 integrity-check 是写形态命令）。
	// 单独一个字段而不是"FTSDesync 为空 = 一致"：跳过和通过必须能分开，
	// 否则只读入口（GUI）会拿"没查"当"没问题"报给用户。
	FTSUnchecked bool
}

// NotesHealth 体检笔记层：条数分布 + bigram 缺失 + 两张 FTS 与内容表是否一致。
//
// 为什么值得单独查：notes 是 0 行也不会报错的语料层，重建库/搬备份之后
// "有行但 FTS 空" 是它最典型的静默烂法（Doc2Query 那次就是这么掉的）。
func (d *DB) NotesHealth() (NotesHealth, error) {
	var h NotesHealth
	if err := d.r[0].QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(state = 'accepted'), 0), COALESCE(SUM(state = 'pending'), 0), COALESCE(SUM(state = 'superseded'), 0),
		COALESCE(SUM(text_bigram IS NULL OR text_bigram = ''), 0) FROM notes`).
		Scan(&h.Total, &h.Accepted, &h.Pending, &h.Superseded, &h.NoBigram); err != nil {
		return h, err
	}
	if d.w == nil {
		h.FTSUnchecked = true
		return h, nil
	}
	for _, tbl := range []string{"notes_fts", "notes_cjk"} {
		// integrity-check 对 external content 表会逐行比对内容表（实测篡改后报 checksum mismatch）
		if _, err := d.w.Exec(`INSERT INTO ` + tbl + `(` + tbl + `, rank) VALUES('integrity-check', 1)`); err != nil {
			h.FTSDesync = append(h.FTSDesync, tbl)
		}
	}
	return h, nil
}

// NoteTextSet 现有笔记的正文集合（导入去重用）。
// 用正文而不是哈希：笔记是人写的短句，正文相同就是同一条（同一句话改过标点是另一条，可接受）。
func (d *DB) NoteTextSet() (map[string]struct{}, error) {
	rows, err := d.r[0].Query(`SELECT text FROM notes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out[t] = struct{}{}
	}
	return out, rows.Err()
}

// NotesPendingCount 待人工过目的笔记数（pending + provisional）。
//
// 为什么把 provisional 也算进来：它是机器定档、权重减半的"半信半疑"条目，
// 采纳/拒绝才是它该去的地方；只数 pending 会低估积压（实测 pending 恒 0，
// 而 provisional 堆了 15 条 —— 因为自动抽取从没写过 pending）。
func (d *DB) NotesPendingCount() (int, error) {
	var n int
	err := d.r[0].QueryRow(`SELECT COUNT(*) FROM notes WHERE state IN ('pending','provisional')`).Scan(&n)
	return n, err
}

// DigestLastAt 上次周报归纳的时间（meta；`mnemo llm status` 用它判断"够不够 7 天"）。
func (d *DB) DigestLastAt() (int64, error) {
	v, err := d.MetaGet("digest_last_at")
	if err != nil || strings.TrimSpace(v) == "" {
		return 0, nil
	}
	return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
}

// NoteTextExists 正文完全相同的笔记是否已存在（周报/归纳重跑时的去重判据）。
//
// 为什么按"整段正文完全相等"而不是相似度：这里是**幂等**判据（同一窗口跑两遍不该刷重复），
// 不是"找近似重复"（那是 `note dedupe` 的事）。相似度判重会把"改了一个字的结论"吞掉。
func (d *DB) NoteTextExists(text string) (bool, error) {
	var n int
	err := d.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE text = ?1`, text).Scan(&n)
	return n > 0, err
}

// NoteQuoteMaxRunes 引文上限：够长到能定位一句话，够短到不会被当正文备份。
const NoteQuoteMaxRunes = 200

// QuoteTrim 规整引文：折成一行、截到 200 个字符。
//
// 为什么要折成一行：核验是按"逐字出现在来源事件里"做的，而来源事件里换行/缩进千奇百怪。
// 统一把两边的空白压成单空格再比（见 store.QuoteInText），比"存原文再比原文"稳得多。
func QuoteTrim(s string) string {
	s = quoteFold(s)
	if r := []rune(s); len(r) > NoteQuoteMaxRunes {
		s = string(r[:NoteQuoteMaxRunes])
	}
	return s
}

// quoteFold 只做"折空白 + 剔除非法 UTF-8"，**不截断**。
//
// 为什么必须与截断分开（2026-12-04 实测踩的坑）：`QuoteInText` 曾经两边都过 `QuoteTrim`，
// 于是**事件原文也被截到 200 字**——落在事件第 200 字之后的引文永远匹配不上。
// 真库上表现为"337 条补了引文、只有 14 条核验通过"，且失败的那些看起来完全正常。
//
// 非法 UTF-8 也要剔：`events.text` 有 2KB 内联上限，是按字节截的，尾部可能劈开一个多字节字符。
func quoteFold(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.Join(strings.Fields(s), " ")
}

// QuoteInText 引文是否逐字出现在文本里（两边都先压空白）。
//
// 为什么不用 SQL LIKE：事件文本里可能有 % / _，要转义；而且这里要的是"同一套规整"，
// 一个函数两处用（写路径与核验路径）比两边各写一遍可靠。
func QuoteInText(quote, text string) bool {
	q := quoteFold(quote)
	if q == "" {
		return false
	}
	// 文本侧**不截断**：引文可以落在事件原文的任何位置
	return strings.Contains(quoteFold(text), q)
}

// NoteQuoteCheck 在来源会话的事件里找引文，返回 (命中, 事件 id)。
//
// 只在**来源会话内**找：跨会话找到同一句话不能证明这条结论来自那个会话。
func (d *DB) NoteQuoteCheck(sessionID, quote string) (bool, int64, error) {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(quote) == "" {
		return false, 0, nil
	}
	if full, ok := d.ResolveSessionID(sessionID); ok {
		sessionID = full // 短 id 也要能核（老笔记里有一批）
	}
	rows, err := d.r[0].Query(`SELECT id, COALESCE(text,'') FROM events WHERE session_id = ?1`, sessionID)
	if err != nil {
		return false, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			return false, 0, err
		}
		if QuoteInText(quote, text) {
			return true, id, nil
		}
	}
	return false, 0, rows.Err()
}

// NoteIDStr 笔记 id → 命令里能直接粘贴的字符串。
func NoteIDStr(id int64) string {
	if id == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	neg := id < 0
	if neg {
		id = -id
	}
	for id > 0 {
		i--
		buf[i] = byte('0' + id%10)
		id /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// NotesForReview 抽样复核用的候选：`updated_at <= cutoff` 的 accepted 结论，**最旧的在前**。
//
// 为什么单独一条查询：`ListNotes` 按更新时间倒序（那是"最近发生了什么"的口径），
// 而复核要的是"最久没动过的先看" —— 顺序反了，抽样就永远在看最新的那批。
func (d *DB) NotesForReview(cutoff int64, limit int) ([]Note, error) {
	if limit <= 0 {
		limit = 20
	}
	q := `SELECT ` + noteCols + ` FROM notes
		WHERE state = 'accepted' AND updated_at <= ?1
		ORDER BY updated_at ASC, id ASC LIMIT ?2`
	return d.scanNotes(q, cutoff, limit)
}
