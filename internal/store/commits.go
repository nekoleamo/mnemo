package store

import (
	"database/sql"
	"regexp"
	"strings"
)

// 会话 ↔ 提交（session_commits，派生层）。
//
// 为什么做在这个包而不是加一列：`sessions.git_rev` 从 v1 就在，但它只能记"最后一个"，
// 而 origin/review 要的是 sha → 会话 与 会话 → 多条提交。数据来源全是已有的事件文本
// （`git commit` 的成功输出），零模型、零额外抓取，随时可以 DELETE 后重扫：
//
//	[main 8583195] fix(overlay): Mac 代理端口回 10808
//	[detached HEAD abc1234] …
//	[master (root-commit) 1a2b3c4] init
//
// 为什么不解析 `git commit -m …` 的命令行：命令里没有 sha（sha 由 git 生成），
// 只有输出才有；而输出里的那一行同时带标题，正好是 review 要展示的东西。

// commitLine 提取 git commit 的输出行：`[分支 sha] 标题`。
//
// 必须收紧到"像 git 的引用"，不能是"方括号里有 sha"：
//
//	· 括号内 sha 前面必须是**分支名**（`main` / `detached HEAD` / `(root-commit)` 这类），
//	  `[sess:105746b6f9c36093]`、`[full output: rtk recall 105746b6f9c36093]` 都不行 ——
//	  第一次实现用宽正则，在真库上一次抽出 581 条"提交"，全是工具输出的十六进制 id；
//	· `]` 之后必须有空白 + 非空标题（`git commit` 一定会打印提交信息第一行）。
var commitLine = regexp.MustCompile(`^\s*\[(?:[A-Za-z0-9._/-]+|detached\s+HEAD|HEAD)(?:\s+\([a-z-]+\))?\s+([0-9a-f]{7,40})\]\s+(\S.*)$`)

// commitEntry 一条扫出来的提交。
type commitEntry struct {
	SessionID string
	SHA       string
	Subject   string
	TS        int64
	TurnIdx   int
}

// ExtractCommits 扫事件文本补 session_commits（幂等）。
//
// 注意：**不写 sessions.git_rev** —— 那一列在 2026-11-25 的 schema squash 里已经删掉了
// （文档里"列存在但没人写"是旧口径）。"这个会话最后一个提交"由本表 MAX(ts) 得出，
// 不值得为它加回一列。
//
// 扫描面：assistant / tool_result 事件里以 `[` 开头、带方括号 sha 的行。
// limit>0 时只扫最近这么多条事件（维护里用；首扫 20 万条约 1~2 s）。
func (d *DB) ExtractCommits(limit int) (int, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	q := `SELECT session_id, turn_idx, ts, text FROM events
		WHERE (kind = 'tool_result' OR role = 'assistant')
		  AND instr(text, '] ') > 0 AND instr(text, '[') > 0`
	args := []any{}
	if limit > 0 {
		q = `SELECT session_id, turn_idx, ts, text FROM (
			SELECT session_id, turn_idx, ts, text FROM events
			WHERE (kind = 'tool_result' OR role = 'assistant')
			  AND instr(text, '] ') > 0 AND instr(text, '[') > 0
			ORDER BY id DESC LIMIT ?1) ORDER BY ts`
		args = append(args, limit)
	}
	rows, err := d.R().Query(q, args...)
	if err != nil {
		return 0, err
	}
	var found []commitEntry
	for rows.Next() {
		var sid, text string
		var turn int
		var ts int64
		if err := rows.Scan(&sid, &turn, &ts, &text); err != nil {
			rows.Close()
			return 0, err
		}
		for _, ln := range strings.Split(text, "\n") {
			m := commitLine.FindStringSubmatch(ln)
			if m == nil {
				continue
			}
			subj := strings.TrimSpace(m[2])
			if i := strings.IndexAny(subj, "\n"); i > 0 {
				subj = subj[:i]
			}
			found = append(found, commitEntry{SessionID: sid, SHA: m[1], Subject: truncateBytes(subj, 240), TS: ts, TurnIdx: turn})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(found) == 0 {
		return 0, nil
	}
	tx, err := d.w.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	written := 0
	wrote := map[string]struct{}{}
	for _, e := range found {
		if _, dup := wrote[e.SessionID+"\x00"+e.SHA]; dup {
			continue
		}
		wrote[e.SessionID+"\x00"+e.SHA] = struct{}{}
		res, err := tx.Exec(`INSERT OR IGNORE INTO session_commits(session_id, sha, subject, ts, turn_idx)
			VALUES (?,?,?,?,?)`, e.SessionID, e.SHA, e.Subject, e.TS, e.TurnIdx)
		if err != nil {
			return written, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// 已有这条：只补齐标题、扩时间窗（重复扫描不该被算成"新增"）
			if _, err := tx.Exec(`UPDATE session_commits SET
				subject = CASE WHEN ? <> '' THEN ? ELSE subject END,
				ts = MAX(ts, ?), turn_idx = MIN(turn_idx, ?)
				WHERE session_id = ? AND sha = ?`,
				e.Subject, e.Subject, e.TS, e.TurnIdx, e.SessionID, e.SHA); err != nil {
				return written, err
			}
			continue
		}
		written++
	}
	return written, tx.Commit()
}

// CommitRow 会话 ↔ 提交 的一行（origin/review 渲染用）。
type CommitRow struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	Project   string `json:"project"`
	SHA       string `json:"sha"`
	Subject   string `json:"subject"`
	TS        int64  `json:"ts"`
	TurnIdx   int    `json:"turn_idx"`
}

// CommitsBySHA 反查：这个 sha 出现在哪些会话里（前缀匹配，允许只给 7 位）。
func (d *DB) CommitsBySHA(sha string, limit int) ([]CommitRow, error) {
	sha = strings.ToLower(strings.TrimSpace(sha))
	if sha == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	rows, err := d.R().Query(`SELECT c.session_id, COALESCE(s.title,''), COALESCE(s.project,''),
		c.sha, c.subject, c.ts, c.turn_idx
		FROM session_commits c LEFT JOIN sessions s ON s.id = c.session_id
		WHERE s.deleted_at IS NULL AND (c.sha = ?1 OR c.sha LIKE ?1 || '%')
		ORDER BY c.ts DESC LIMIT ?2`, sha, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CommitRow
	for rows.Next() {
		var c CommitRow
		if err := rows.Scan(&c.SessionID, &c.Title, &c.Project, &c.SHA, &c.Subject, &c.TS, &c.TurnIdx); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CommitsOfSession 正查：这个会话产出了哪些提交（时间正序）。
func (d *DB) CommitsOfSession(sid string, limit int) ([]CommitRow, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.R().Query(`SELECT c.session_id, COALESCE(s.title,''), COALESCE(s.project,''),
		c.sha, c.subject, c.ts, c.turn_idx
		FROM session_commits c LEFT JOIN sessions s ON s.id = c.session_id
		WHERE c.session_id = ?1 ORDER BY c.ts ASC LIMIT ?2`, sid, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CommitRow
	for rows.Next() {
		var c CommitRow
		if err := rows.Scan(&c.SessionID, &c.Title, &c.Project, &c.SHA, &c.Subject, &c.TS, &c.TurnIdx); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PromptBefore 提交那一轮之前最近的一条用户提问（origin 的"哪条提问产生了它"）。
func (d *DB) PromptBefore(sid string, turnIdx int) (string, int, error) {
	var text string
	var turn int
	err := d.R().QueryRow(`SELECT text, turn_idx FROM events
		WHERE session_id = ?1 AND role = 'user' AND kind = 'turn' AND turn_idx <= ?2
		ORDER BY turn_idx DESC LIMIT 1`, sid, turnIdx).Scan(&text, &turn)
	if err == sql.ErrNoRows {
		return "", 0, nil
	}
	return text, turn, err
}
