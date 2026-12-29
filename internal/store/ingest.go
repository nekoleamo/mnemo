package store

import (
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/nekoleamo/mnemo/internal/redact"

	"github.com/nekoleamo/mnemo/internal/project"
)

// InlineMax events.text 内联保留的字节数（也就是进 FTS 的部分）。
// 原文一旦超过它就被截断，**所以外置阈值必须等于它**：只要被截断，全文就写进 event_blobs。
// 该值直接决定 FTS 三张表的体积，是磁盘成本的主要旋钮。
// 2026-11-23 拍板：默认 2KB —— 真实语料 475 会话实测 1.0GB→812MB。
// 2026-11-23 修复：早先外置阈值另立 8KB，导致 2~8KB 的文本尾巴被静默丢掉
// （本机库里 18,057 条事件只有 2KB 前缀、没有 event_blobs 行）；现在两个阈值合一。
var InlineMax = 2 * 1024

// Source 采集源。
//
// Enabled 是 SourcesAll 的**只读输出**（来自 sources.enabled）：索引循环据此跳过停用源。
// UpsertSource 是登记/更新路径，恒以 enabled=1 插入且 ON CONFLICT 不改 enabled
// —— 不要把 Enabled 接进 ON CONFLICT 的 SET，否则 init/status 会把停用源静默复活。
type Source struct {
	ID      string
	Kind    string
	Root    string
	Enabled bool
}

// SessionRow 会话索引行。
type SessionRow struct {
	ID        string
	SourceID  string
	Harness   string
	Project   string
	Cwd       string
	StartedAt int64
	EndedAt   int64
	Turns     int
	Title     string
	// ParentID 父会话 id（v22）：wf 的子会话挂在父会话下面。
	// 空 = 顶层会话（或该 harness 不提供），覆盖率由 doctor 报。
	ParentID string
}

// EventRow 事件行。Text 超过 InlineMax 时自动外置到 event_blobs（完整原文），只在 events 留前缀。
type EventRow struct {
	SessionID string
	TurnIdx   int
	TS        int64
	Role      string
	Kind      string
	Text      string
	ToolName  string
	Path      string
	ExitCode  *int
}

// zstdMinBytes 小于这个字节数不值得压缩（zstd 的帧头 + 小文本的熵都划不来）。
const zstdMinBytes = 1 << 10

// encodeBlob 大文本落库前的压缩：能省就省，压缩后反而更大的就用原样。
// 读侧按 codec 分派（BlobText），老库里的 'none' 行不需要迁移。
func encodeBlob(text []byte) (string, []byte) {
	if len(text) < zstdMinBytes {
		return "none", text
	}
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return "none", text
	}
	if _, err := enc.Write(text); err != nil {
		enc.Close()
		return "none", text
	}
	if err := enc.Close(); err != nil {
		return "none", text
	}
	if buf.Len() >= len(text) {
		return "none", text
	}
	return "zstd", buf.Bytes()
}

// BlobText 读回某个事件的外置全文（按 codec 分派）。慢路径：只有需要全文时才调。
func (d *DB) BlobText(eventID int64) (string, error) {
	var codec string
	var data []byte
	if err := d.R().QueryRow(`SELECT codec, data FROM event_blobs WHERE event_id = ?1`, eventID).Scan(&codec, &data); err != nil {
		return "", err
	}
	switch codec {
	case "none", "":
		return string(data), nil
	case "zstd":
		dec, err := zstd.NewReader(bytes.NewReader(data))
		if err != nil {
			return "", err
		}
		defer dec.Close()
		out, err := io.ReadAll(dec)
		if err != nil {
			return "", err
		}
		return string(out), nil
	}
	return "", fmt.Errorf("未知 codec %q（event %d）", codec, eventID)
}

// NowMS 当前 UTC 毫秒。
func NowMS() int64 { return time.Now().UTC().UnixMilli() }

// UpsertSource 登记采集源（存在则只更新路径）。
func (d *DB) UpsertSource(s Source) error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`INSERT INTO sources(id, kind, root, enabled, cursor_json)
		VALUES (?1, ?2, ?3, 1, '{}')
		ON CONFLICT(id) DO UPDATE SET kind = excluded.kind, root = excluded.root`,
		s.ID, s.Kind, s.Root)
	return err
}

// LoadCursor 读某源上次成功索引的游标。
func (d *DB) LoadCursor(sourceID string) (string, error) {
	var c sql.NullString
	// 读路径走读连接：d.w 在只读句柄（MCP 常驻进程默认）上是 nil，会 nil 解引用 panic。
	err := d.r[0].QueryRow(`SELECT cursor_json FROM sources WHERE id = ?1`, sourceID).Scan(&c)
	if err != nil {
		return "", err
	}
	if !c.Valid || c.String == "" {
		return "{}", nil
	}
	return c.String, nil
}

// SaveCursor 写游标并标记一次成功索引（last_ok_at 驱动 doctor 的停更告警）。
func (d *DB) SaveCursor(sourceID, cursorJSON string) error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`UPDATE sources SET cursor_json = ?2, last_ok_at = ?3, last_error = NULL
		WHERE id = ?1`, sourceID, cursorJSON, NowMS())
	return err
}

// FailCursor 记录一次失败：last_error 必须落库，静默失败是头号敌人。
func (d *DB) FailCursor(sourceID string, cause error) error {
	if d.w == nil {
		return ErrReadOnly
	}
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	_, err := d.w.Exec(`UPDATE sources SET last_error = ?2, last_error_at = ?3 WHERE id = ?1`,
		sourceID, msg, NowMS())
	return err
}

// UpsertSession 写会话元信息（重复索引时只补变化字段，不覆盖已算出的摘要）。
func (d *DB) UpsertSession(s SessionRow) error {
	if d.w == nil {
		return ErrReadOnly
	}
	// B0：sessions.project 在 adapter 里就是裸 cwd（adapter.go:247），写路径统一过 Normalize。
	// 不归一的话 `--project mnemo` 筛不到会话，而笔记/事实已经归一一半，两边判断还不一致。
	s.Project = project.Normalize(s.Project)
	_, err := d.w.Exec(`INSERT INTO sessions
		(id, source_id, harness, project, cwd, started_at, ended_at, turn_count, title, parent_id)
		VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10)
		ON CONFLICT(id) DO UPDATE SET
			ended_at   = MAX(sessions.ended_at, excluded.ended_at),
			turn_count = MAX(sessions.turn_count, excluded.turn_count),
			title      = COALESCE(NULLIF(sessions.title, ''), excluded.title),
			-- project 要跟着更新列走：index --reread-headers 重读到的真实 project 以前落不进来，
			-- 三级链上的错值只能等下一次 upsert 才自愈（2026-12-08 审查）。空值不覆盖旧值，
			-- 与下面父边的口径一致。
			project    = COALESCE(NULLIF(excluded.project, ''), sessions.project),
			-- 父边只在"新值非空"时改写：续读/重跑时取不到头行，别把已有的边抹掉
			parent_id  = COALESCE(NULLIF(excluded.parent_id, ''), sessions.parent_id)`,
		s.ID, s.SourceID, s.Harness, s.Project, s.Cwd, s.StartedAt, s.EndedAt, s.Turns, nullIfEmpty(s.Title), s.ParentID)
	if err != nil {
		return err
	}
	return d.inheritProject(s.ID, s.ParentID)
}

// inheritProject 父子之间的项目归属（v22）。
//
// 为什么要这一步（2026-12-06）：wf 子会话的 cwd 常是 worktree 或临时目录，按 cwd 归一出来的
// project 与父会话不同 —— 而 `--project` 过滤、笔记/事实的先验权重都按 project 算，
// 于是同一轮工作被切成两个项目，两边都只看到一半证据。
//
// 两个方向都要做（索引顺序不确定）：
//  1. 子会话刚到、父已存在 → 子继承父；
//  2. 父刚到、子已存在 → 把父的 project 推给它的子（幂等）。
func (d *DB) inheritProject(id, parentID string) error {
	if parentID != "" {
		if _, err := d.w.Exec(`UPDATE sessions
			SET project = COALESCE((SELECT NULLIF(project,'') FROM sessions WHERE id = ?2), project)
			WHERE id = ?1
			  AND project <> COALESCE((SELECT NULLIF(project,'') FROM sessions WHERE id = ?2), project)`,
			id, parentID); err != nil {
			return err
		}
	}
	// 这个 id 自己可能是别人的父：把它（现在已经归好的）project 推给**全部后代**。
	// 父的 project 为空时**不要推下去**（2026-12-08 审查 B2）：`--reread-headers` 会对每个
	// 带父边的文件各跑一次，父会话没有 project（老会话头里没 cwd）就会把子会话真实的
	// project 一并抹成空串 —— 上面那条（子 → 父）有 NULLIF 保护，这条漏了。
	//
	// 为什么递归（2026-12-08 审查）：只推一层时三级链（p→c→g）的结果取决于入库顺序 ——
	// 孙→子→父 顺序入库留下 g.project=子会话的 worktree 名，project 又不在 ON CONFLICT 的
	// 更新列里，错值要等父会话下次被 upsert 才自愈。这里一条 WITH RECURSIVE 把该 id 的
	// 所有后代一起刷掉，顺序就不再重要。
	_, err := d.w.Exec(`WITH RECURSIVE down(id) AS (
			SELECT id FROM sessions WHERE parent_id = ?1 AND COALESCE(deleted_at,0) = 0
			UNION
			SELECT s.id FROM sessions s JOIN down ON s.parent_id = down.id
			WHERE COALESCE(s.deleted_at,0) = 0
		)
		UPDATE sessions
		SET project = (SELECT NULLIF(project,'') FROM sessions WHERE id = ?1)
		WHERE id IN (SELECT id FROM down)
		  AND COALESCE((SELECT NULLIF(project,'') FROM sessions WHERE id = ?1), project) <> COALESCE(project,'')`, id)
	return err
}

// InsertEvents 批量写事件，返回真正新增的条数（hash 冲突的重复事件被忽略）。
func (d *DB) InsertEvents(evs []EventRow) (int, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	if len(evs) == 0 {
		return 0, nil
	}
	tx, err := d.w.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	ins, err := tx.Prepare(`INSERT OR IGNORE INTO events
		(session_id, turn_idx, ts, role, kind, text, text_norm, tool_name, path, exit_code, hash)
		VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11)`)
	if err != nil {
		return 0, err
	}
	defer ins.Close()
	// events_cjk 是 contentless FTS5（schema v4）：**不能靠触发器**（它不支持 legacy 'delete'），
	// 所以它的写/删都在这里与事件同一个事务里做。bigram 算一次，写库与索引共用。
	insCJK, err := tx.Prepare(`INSERT INTO events_cjk(rowid, text_bigram) VALUES (?1,?2)`)
	if err != nil {
		return 0, err
	}
	defer insCJK.Close()
	insBlob, err := tx.Prepare(`INSERT OR REPLACE INTO event_blobs(event_id, codec, data) VALUES (?1,?2,?3)`)
	if err != nil {
		return 0, err
	}
	defer insBlob.Close()

	added := 0
	for _, e := range evs {
		text := e.Text
		// 空文本事件既检索不到，又会被 hash 去重（ux_events_hash 是全局唯一）——
		// 意味着第二个会话的空事件会被吞掉，看起来"事件挂在了别的会话名下"。
		// 这类事件一律不落库（适配器侧也会拦住，这里是最后一道）。
		if strings.TrimSpace(text) == "" {
			continue
		}
		// 入库打码：会话日志里天然会有 key（`export XX=sk-…`、curl 的 Authorization、
		// 贴一段 .env、调私钥文件）。原样入库就会顺着注入（给另一个 harness）、
		// `mnemo sync`（搬结论层）、备份/分享 .db 三条路扩散出去。
		// 打码点只能在写库这一处 —— 注入时打码只是把泄露绕到同步与备份上去了。
		//
		// ⚠️ 去重键（hash）必须与打码无关：老库里的事件 hash 是按**明文**算的，
		// 如果这里改用打码后的文本算 hash，升级后一旦重读同一行（游标重置、
		// 会话文件末尾变更触发整文件重读），同一个事件就会被当成新事件再存一遍。
		raw := text
		if redact.Enabled() {
			text, _ = redact.Apply(text)
		}
		var blob []byte
		if len(text) > InlineMax {
			blob = []byte(text) // 会被截断 → 原文必须完整留一份（已打码）
			text = TruncateUTF8(text, InlineMax)
		}
		norm := Normalize(text)
		hash := Hash(Normalize(TruncateUTF8(raw, InlineMax)))
		bigram := Bigrams(norm)
		// text_norm 用 Go 的 Normalize（unicode 小写 + 空白折叠 + 去零宽）；v6 起它又是实体列 ——
		// SQL 侧只有 lower()（只折 ASCII），做不到等价归一化（§71 回滚记录）。
		res, err := ins.Exec(e.SessionID, e.TurnIdx, e.TS, e.Role, e.Kind, text, norm,
			nullIfEmpty(e.ToolName), nullIfEmpty(e.Path), e.ExitCode, hash)
		if err != nil {
			return added, fmt.Errorf("写事件: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue // 内容 hash 已见过
		}
		id, err := res.LastInsertId()
		if err != nil {
			return added, err
		}
		if bigram != "" {
			if _, err := insCJK.Exec(id, bigram); err != nil {
				return added, fmt.Errorf("写事件 bigram 索引: %w", err)
			}
		}
		if blob != nil {
			codec, data := encodeBlob(blob)
			if _, err := insBlob.Exec(id, codec, data); err != nil {
				return added, fmt.Errorf("写 event_blobs: %w", err)
			}
		}
		added++
	}
	if err := tx.Commit(); err != nil {
		return added, err
	}
	return added, nil
}

// TruncateUTF8 按字节截断但不切坏 UTF-8 字符。
func TruncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// MaxTurnIdx 读某会话已入库的最大轮次（增量索引时接着编号）。
func (d *DB) MaxTurnIdx(sessionID string) (int, error) {
	var n int
	// 读路径走读连接（同上：只读句柄上 d.w 是 nil）
	err := d.r[0].QueryRow(`SELECT COALESCE(MAX(turn_idx), 0) FROM events WHERE session_id = ?1`, sessionID).Scan(&n)
	return n, err
}

// SessionFiles 会话碰过的文件（去重、按最近出现排序）。
//
// 以前这读过 sessions.files_json —— 那一列从来没有写过（2026-11-25 删除），
// 所以 `sessions show` 的文件列表一直是空的。现在直接从 events.path 现算：
// 数据本来就都在，"多存一份"只会多一个不一致的来源。
func (d *DB) SessionFiles(sid string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.R().Query(`SELECT path, MAX(id) AS last_id FROM events
		WHERE session_id = ?1 AND path IS NOT NULL AND path <> ''
		GROUP BY path ORDER BY last_id DESC LIMIT ?2`, sid, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		var id int64
		if err := rows.Scan(&p, &id); err != nil {
			return out, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ParentCoverage 父子边的覆盖与可解析率（doctor 用）。
//
// 为什么要单独报（2026-12-06）：wf 子会话入库后，"有多少会话挂了父边"决定
// "上一轮定的验收条件"这类跨会话问题能不能答；而边写坏了（父 id 对不上）比没有边更糟 ——
// 所以除了覆盖还要报"能解析到父会话的有几条"。
func (d *DB) ParentCoverage() (withParent, resolvable, total int, err error) {
	// 只数活会话：`forget` 之后这些数必须回退（forget.go 的读路径不变量），
	// 否则故意删掉的语料还会继续算进"这个源值不值得收"的判断（2026-12-08 审查）。
	if err = d.r[0].QueryRow(`SELECT COUNT(*), COALESCE(SUM(parent_id <> ''),0) FROM sessions
		WHERE COALESCE(deleted_at,0) = 0`).
		Scan(&total, &withParent); err != nil {
		return 0, 0, 0, err
	}
	err = d.r[0].QueryRow(`SELECT COUNT(*) FROM sessions c JOIN sessions p ON p.id = c.parent_id
		WHERE COALESCE(c.deleted_at,0) = 0 AND COALESCE(p.deleted_at,0) = 0`).Scan(&resolvable)
	return withParent, resolvable, total, err
}

// ParentCoverageOf 某个源内的父子边覆盖（doctor 按源报）。
func (d *DB) ParentCoverageOf(sourceID string) (withParent, total int, err error) {
	err = d.r[0].QueryRow(`SELECT COUNT(*), COALESCE(SUM(parent_id <> ''),0) FROM sessions
		WHERE source_id = ?1 AND COALESCE(deleted_at,0) = 0`,
		sourceID).Scan(&total, &withParent)
	return withParent, total, err
}

// SourceIngestStats 某个源在库里的体量（会话 / 事件 / 文本字节）：doctor 用它报"库增重"。
//
// 为什么不用库文件大小：整库 1 GB 里混着 pi/claude 的语料与派生层，说"涨了多少"没有意义；
// 按源统计文本字节才能回答"把这个源收进来，库重了多少"。
func (d *DB) SourceIngestStats(sourceID string) (sessions, events int, textBytes int64, err error) {
	if err = d.r[0].QueryRow(`SELECT COUNT(*) FROM sessions WHERE source_id = ?1 AND COALESCE(deleted_at,0) = 0`,
		sourceID).Scan(&sessions); err != nil {
		return 0, 0, 0, err
	}
	// `LENGTH(text)` 在 SQLite 里是**字符数**，中文语料下比字节小数倍（refill.go 同款坑，
	// 那里用 CAST(text AS BLOB)）；超过 InlineMax 的尾巴只存在 event_blobs，也要算进来 ——
	// doctor 拿这个数当"这个源让库重了多少"，漏掉长 tool 输出就少算了主体。
	err = d.r[0].QueryRow(`SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(e.text AS BLOB))),0) FROM events e
		JOIN sessions s ON s.id = e.session_id
		WHERE s.source_id = ?1 AND COALESCE(s.deleted_at,0) = 0`, sourceID).Scan(&events, &textBytes)
	if err != nil {
		return sessions, events, textBytes, err
	}
	var blobBytes int64
	err = d.r[0].QueryRow(`SELECT COALESCE(SUM(LENGTH(b.data)),0) FROM event_blobs b
		JOIN events e ON e.id = b.event_id
		JOIN sessions s ON s.id = e.session_id
		WHERE s.source_id = ?1 AND COALESCE(s.deleted_at,0) = 0`, sourceID).Scan(&blobBytes)
	return sessions, events, textBytes + blobBytes, err
}

// SessionParent 父会话 id（空 = 顶层会话）。
func (d *DB) SessionParent(id string) (string, error) {
	var p string
	err := d.r[0].QueryRow(`SELECT COALESCE(parent_id,'') FROM sessions WHERE id = ?1`, id).Scan(&p)
	return p, err
}

// SessionChild 父子边上的另一端（给 `sessions show` 与 trail 的一跳用）。
type SessionChild struct {
	ID        string
	Title     string
	Project   string
	StartedAt int64
	Turns     int
}

// SessionChildren 这个会话的子会话（时间正序，最多 limit 个）。
func (d *DB) SessionChildren(id string, limit int) ([]SessionChild, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.r[0].Query(`SELECT id, COALESCE(title,''), COALESCE(project,''), started_at, COALESCE(turn_count,0)
		FROM sessions WHERE parent_id = ?1 AND deleted_at IS NULL ORDER BY started_at ASC LIMIT ?2`, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionChild
	for rows.Next() {
		var c SessionChild
		if err := rows.Scan(&c.ID, &c.Title, &c.Project, &c.StartedAt, &c.Turns); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SessionFamilyOf 每个入参会话的同族成员（父 / 子 / 兄弟各一跳；按时间正序；不含入参本身）。
//
// 为什么按「家族」而不是按方向取（2026-12-07）：wf 的子会话是同一个父会话下的分工
// （各路审查/复核），只补父或只补子各漏一半 —— 而且父会话往往只留了「调用一次 subagent」
// 这类派活记录，词法上根本匹配不上要问的东西（见 internal/retrieve/familyexpand.go）。
// 所以先按入参解析出「家族根」（自己的父，没有父就是自己），再取该根下的全部会话。
func (d *DB) SessionFamilyOf(ids []string) (map[string][]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := d.r[0].Query(`SELECT id, COALESCE(parent_id,'') FROM sessions WHERE id IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	root := make(map[string]string, len(ids)) // 入参 → 家族根
	for rows.Next() {
		var id, parent string
		if err := rows.Scan(&id, &parent); err != nil {
			rows.Close()
			return nil, err
		}
		if parent == "" {
			parent = id
		}
		root[id] = parent
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(root) == 0 {
		return nil, nil
	}
	// 坏父边（父会话行不存在 —— 正是 ParentCoverage.resolvable 报的那种）不能当家族根：
	// 用它去查成员只会命中入参自己、随后又被"不含入参"排除掉，于是返回空家族，连该会话
	// 真实的子会话也一起丢了 —— 比没有边更糟（2026-12-08 审查）。解析不到就退回用自身作根。
	if err := func() error {
		want := make([]any, 0, len(root))
		seen := map[string]struct{}{}
		for _, r := range root {
			if _, ok := seen[r]; ok {
				continue
			}
			seen[r] = struct{}{}
			want = append(want, r)
		}
		if len(want) == 0 {
			return nil
		}
		wph := strings.TrimSuffix(strings.Repeat("?,", len(want)), ",")
		hrows, err := d.r[0].Query(`SELECT id FROM sessions WHERE id IN (`+wph+`)`, want...)
		if err != nil {
			return err
		}
		exists := make(map[string]struct{}, len(want))
		for hrows.Next() {
			var id string
			if err := hrows.Scan(&id); err != nil {
				hrows.Close()
				return err
			}
			exists[id] = struct{}{}
		}
		hrows.Close()
		if err := hrows.Err(); err != nil {
			return err
		}
		for seed, r := range root {
			if _, ok := exists[r]; !ok {
				root[seed] = seed
			}
		}
		return nil
	}(); err != nil {
		return nil, err
	}
	roots := make([]any, 0, len(root))
	seenRoot := make(map[string]struct{}, len(root))
	for _, r := range root {
		if _, ok := seenRoot[r]; ok {
			continue
		}
		seenRoot[r] = struct{}{}
		roots = append(roots, r)
	}
	rph := strings.TrimSuffix(strings.Repeat("?,", len(roots)), ",")
	all := append(append([]any{}, roots...), roots...)
	mrows, err := d.r[0].Query(`SELECT id, COALESCE(parent_id,'') FROM sessions
		WHERE (id IN (`+rph+`) OR parent_id IN (`+rph+`)) AND deleted_at IS NULL
		ORDER BY started_at ASC`, all...)
	if err != nil {
		return nil, err
	}
	defer mrows.Close()
	rootSet := make(map[string]struct{}, len(roots))
	for _, r := range roots {
		if id, ok := r.(string); ok {
			rootSet[id] = struct{}{}
		}
	}
	byRoot := make(map[string][]string, len(roots))
	for mrows.Next() {
		var id, parent string
		if err := mrows.Scan(&id, &parent); err != nil {
			return nil, err
		}
		// 家族根自己一律按**自己的 id** 归桶（2026-12-08 审查）：以前按成员自己的
		// parent_id 归桶，根那一行会被塞进祖父的桶里 —— 于是「父/子/兄弟各一跳」在
		// 三层链上失效（seed 在中间层时一个子都取不到）。
		if _, isRoot := rootSet[id]; !isRoot {
			if parent == "" {
				parent = id
			}
		} else {
			parent = id
		}
		byRoot[parent] = append(byRoot[parent], id)
	}
	if err := mrows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(root))
	for seed, r := range root {
		var members []string
		for _, id := range byRoot[r] {
			if id != seed {
				members = append(members, id)
			}
		}
		if len(members) > 0 {
			out[seed] = members
		}
	}
	return out, nil
}

// SessionOrigin 会话的「来源 + 有没有父边」：家族通道判断能不能把它当族员。
//
// 为什么需要（2026-12-08）：pi 的**派活子会话**（有父边的兜底裁决 / subagent 会话）是
// 「同一轮任务的另一把尺」，不是同一份证据 —— 整块提到头部只会把真值挤出去
// （wf-multihop 活库快照实测 R@8 0.08 → 0.28）。但同样来自 pi 的**顶层会话**不能一起挡：
// multi-pages 那套集的族员提升正是靠它们（挡住会让 hit@1 掉 1）。
type SessionOrigin struct {
	Source string
	Parent string // 空串 = 没有父边（不是派活子会话）
}

// SessionOrigins 批量取会话的来源与父边（不存在的会话不会出现在结果里）。
func (d *DB) SessionOrigins(ids []string) (map[string]SessionOrigin, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := d.r[0].Query(`SELECT id, source_id, COALESCE(parent_id,'') FROM sessions WHERE id IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]SessionOrigin, len(ids))
	for rows.Next() {
		var id string
		var o SessionOrigin
		if err := rows.Scan(&id, &o.Source, &o.Parent); err != nil {
			return nil, err
		}
		out[id] = o
	}
	return out, rows.Err()
}
