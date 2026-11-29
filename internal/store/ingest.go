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
type Source struct {
	ID   string
	Kind string
	Root string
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
	_, err := d.w.Exec(`INSERT INTO sources(id, kind, root, enabled, cursor_json)
		VALUES (?1, ?2, ?3, 1, '{}')
		ON CONFLICT(id) DO UPDATE SET kind = excluded.kind, root = excluded.root`,
		s.ID, s.Kind, s.Root)
	return err
}

// LoadCursor 读某源上次成功索引的游标。
func (d *DB) LoadCursor(sourceID string) (string, error) {
	var c sql.NullString
	err := d.w.QueryRow(`SELECT cursor_json FROM sources WHERE id = ?1`, sourceID).Scan(&c)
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
	_, err := d.w.Exec(`UPDATE sources SET cursor_json = ?2, last_ok_at = ?3, last_error = NULL
		WHERE id = ?1`, sourceID, cursorJSON, NowMS())
	return err
}

// FailCursor 记录一次失败：last_error 必须落库，静默失败是头号敌人。
func (d *DB) FailCursor(sourceID string, cause error) error {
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
	// B0：sessions.project 在 adapter 里就是裸 cwd（adapter.go:247），写路径统一过 Normalize。
	// 不归一的话 `--project mnemo` 筛不到会话，而笔记/事实已经归一一半，两边判断还不一致。
	s.Project = project.Normalize(s.Project)
	_, err := d.w.Exec(`INSERT INTO sessions
		(id, source_id, harness, project, cwd, started_at, ended_at, turn_count, title)
		VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9)
		ON CONFLICT(id) DO UPDATE SET
			ended_at   = MAX(sessions.ended_at, excluded.ended_at),
			turn_count = MAX(sessions.turn_count, excluded.turn_count),
			title      = COALESCE(NULLIF(sessions.title, ''), excluded.title)`,
		s.ID, s.SourceID, s.Harness, s.Project, s.Cwd, s.StartedAt, s.EndedAt, s.Turns, nullIfEmpty(s.Title))
	return err
}

// InsertEvents 批量写事件，返回真正新增的条数（hash 冲突的重复事件被忽略）。
func (d *DB) InsertEvents(evs []EventRow) (int, error) {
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
	err := d.w.QueryRow(`SELECT COALESCE(MAX(turn_idx), 0) FROM events WHERE session_id = ?1`, sessionID).Scan(&n)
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
