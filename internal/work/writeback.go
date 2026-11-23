package work

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 会话 transcript 重建（把库里的结构写回 agent 的原始记录格式）。
//
// 场景：agent 清理了旧会话文件（pi 的 ~/.pi/agent/sessions 是按目录滚动的），
// 但 mnemo 库里还留着**事件流**——于是可以把文件"放回去"，让 resume 命令重新可用。
//
// 三条必须说清的边界（写在命令输出里，不靠用户猜）：
//  1. **凭据已打码**：入库时就把 sk-…/ghp_…/PEM 换成 sk-1…f9a2，写回的是打码后的文本，不可逆；
//  2. **超长正文来自 event_blobs**：events.text 只留前 2 KB，写回时按 blob 取全文（也是打码后的）；
//  3. **harness 专有字段没法重建**：pi 的 custom / model_change / thinking_level_change /
//     工具调用的结构化 args 都不在库里（只存了文本），所以重建出来是**线性消息流**：
//     能加载、能读、能继续聊，但工具调用的原始结构与扩展事件会丢。
//
// 只支持 pi（结构最简单、且有明确 schema）；其它 harness 明确报"暂不支持"而不是写一个坏文件。

// WriteBackStats 重建结果的统计（打印给用户看）。
type WriteBackStats struct {
	Path     string `json:"path"`
	Sessions string `json:"session_id"`
	Messages int    `json:"messages"`
	Skipped  int    `json:"skipped"`
	Bytes    int    `json:"bytes"`
	Redacted bool   `json:"redacted"`
}

// PiSessionPath pi 的会话文件路径：<root>/<bucket>/<时间戳>_<id>.jsonl。
//
// bucket 规则（实测 `~/.pi/agent/sessions` 下的目录名）：
// cwd 去掉前导 `/`、`/`→`-`，再前后各包一层 `--`。
func PiSessionPath(root, cwd, sid string, startedAt int64) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		cwd = "-"
	}
	bucket := "--" + strings.ReplaceAll(strings.TrimPrefix(cwd, "/"), "/", "-") + "--"
	ts := time.UnixMilli(startedAt).UTC().Format("2006-01-02T15-04-05-000Z")
	return filepath.Join(root, bucket, ts+"_"+sid+".jsonl")
}

// WriteBackPi 把一条 pi 会话重建为 session jsonl（返回内容与统计，不落盘）。
//
// 行格式（对照真实 transcript）：
//
//	{"type":"session","version":3,"id":<sid>,"timestamp":<ISO>,"cwd":<cwd>}
//	{"type":"message","id":<8hex>,"parentId":<8hex>,"timestamp":<ISO>,"message":{"role":…,"content":…}}
//
// id/parentId 生成线性链（真实会话是树，库里没有父子关系，只能线性化）。
func WriteBackPi(db *store.DB, sid string) ([]byte, WriteBackStats, error) {
	var cwd, harness string
	var startedAt int64
	if err := db.R().QueryRow(`SELECT COALESCE(cwd,''), COALESCE(harness,''), started_at
		FROM sessions WHERE id = ?1 AND deleted_at IS NULL`, sid).Scan(&cwd, &harness, &startedAt); err != nil {
		return nil, WriteBackStats{}, fmt.Errorf("找不到会话 %s：%w", shortID(sid), err)
	}
	if h := strings.ToLower(harness); h != "pi" {
		return nil, WriteBackStats{}, fmt.Errorf("write-back 目前只支持 pi（这个会话来自 %s）；其它 harness 用 `mnemo sessions share %s` 导出", harness, shortID(sid))
	}

	rows, err := db.R().Query(`SELECT id, turn_idx, ts, role, kind, COALESCE(tool_name,''), COALESCE(path,''), text
		FROM events WHERE session_id = ?1 ORDER BY turn_idx, id`, sid)
	if err != nil {
		return nil, WriteBackStats{}, err
	}
	defer rows.Close()

	type ev struct {
		id               int64
		turn, ts         int64
		role, kind, tool string
		path, text       string
	}
	var evs []ev
	for rows.Next() {
		var e ev
		var path, text string
		if err := rows.Scan(&e.id, &e.turn, &e.ts, &e.role, &e.kind, &e.tool, &path, &text); err != nil {
			return nil, WriteBackStats{}, err
		}
		e.path, e.text = path, text
		evs = append(evs, e)
	}
	if err := rows.Err(); err != nil {
		return nil, WriteBackStats{}, err
	}

	var b strings.Builder
	stats := WriteBackStats{Sessions: sid}
	header := map[string]any{
		"type": "session", "version": 3, "id": sid,
		"timestamp": time.UnixMilli(startedAt).UTC().Format(time.RFC3339Nano), "cwd": cwd,
	}
	hb, err := json.Marshal(header)
	if err != nil {
		return nil, stats, err
	}
	b.Write(hb)
	b.WriteByte('\n')

	prevID := ""
	msgIdx := 0
	for _, e := range evs {
		// 只重建"对话消息"：tool 角色的结果在 pi 里挂在 assistant 的 toolResult 里，
		// 结构已丢（见文件头注释）——写回去只会变成一串看不懂的 tool 输出，干脆跳过。
		if e.role != "user" && e.role != "assistant" {
			stats.Skipped++
			continue
		}
		text := strings.TrimSpace(e.text)
		if text == "" {
			stats.Skipped++
			continue
		}
		// 超 2 KB 的正文在 event_blobs 里（同样是打码后的全文）
		if full, truncated, err := eventFullText(db, e.id); err == nil && truncated {
			text = strings.TrimSpace(full)
			stats.Redacted = true
		}
		id := fmt.Sprintf("%08x", 0x10000000+msgIdx*7+len(e.role))
		// pi 的 content 是**分片数组**（`[{"type":"text","text":…}]`），不是字符串 ——
		// 写成字符串会直接炸在 `content.flatMap is not a function`（2026-11-26 实测）。
		msgBody := map[string]any{
			"role":      e.role,
			"content":   []map[string]any{{"type": "text", "text": text}},
			"timestamp": e.ts, // pi 的 message.timestamp 是**毫秒数**，行级 timestamp 才是 ISO
		}
		// assistant 必须带 usage（pi 读 `usage.totalTokens`，缺了报 "Cannot read properties of undefined"）。
		// 我们只有事件数和文本，没有真实 token 账，给 0 并注明：它只影响界面显示，不影响会话可用。
		if e.role == "assistant" {
			msgBody["usage"] = map[string]any{"inputTokens": 0, "outputTokens": 0, "totalTokens": 0}
		}
		msg := map[string]any{
			"type": "message", "id": id, "parentId": prevID,
			"timestamp": time.UnixMilli(e.ts).UTC().Format(time.RFC3339Nano),
			"message":   msgBody,
		}
		line, err := json.Marshal(msg)
		if err != nil {
			return nil, stats, err
		}
		b.Write(line)
		b.WriteByte('\n')
		prevID = id
		msgIdx++
	}
	stats.Messages = msgIdx
	stats.Bytes = b.Len()
	return []byte(b.String()), stats, nil
}
