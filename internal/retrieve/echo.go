package retrieve

import (
	"fmt"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 回声抑制（P2）：默认排除来源 = 当前会话的候选。
//
// 为什么要它：本会话蒸馏出的记忆（notes.source_session == 当前会话）再回注到同一会话，
// 模型只是在复读自己的话，既占预算又会把刚说过的话当"历史证据"；当前会话自己的
// transcript 命中同理。只做 SourceSession == 当前会话精确匹配（不匹配同链/同项目，
// 避免误伤跨会话接续）；MNEMO_ECHO=0 一键逃生。
//
// 会话命中的额外守卫：只有**近期（7 天内开始）**的会话才当作"当前会话"回声，
// 避免回放/测试把历史会话 id 传给 --session 时被误当回声全部屏蔽。

// EchoSessionRecencyMS 会话命中算"当前会话"的时间窗（7 天）。
const EchoSessionRecencyMS = 7 * 24 * 3600 * 1000

// EchoSuppressOn 回声抑制开关（判定在 store.EchoSuppressOn，与 inject 共用一份）。
func EchoSuppressOn() bool { return store.EchoSuppressOn() }

// filterEchoSids 从候选 sid 里剔掉来源 = 当前会话的那些，返回保留列表与被挡条数。
//
// 笔记命中：notes.source_session 精确比较；会话命中：sid == 当前会话且近期开始。
func (r *Recaller) filterEchoSids(sids []string, session string) ([]string, int, error) {
	session = strings.TrimSpace(session)
	if session == "" || !EchoSuppressOn() {
		return sids, 0, nil
	}
	var noteIDs []int64
	var sessIDs []string
	for _, sid := range sids {
		if id := noteID(sid); id != 0 {
			noteIDs = append(noteIDs, id)
			continue
		}
		if strings.Contains(sid, ":") {
			continue // 页/文档等伪会话没有 source_session
		}
		sessIDs = append(sessIDs, sid)
	}
	noteSrc := map[int64]string{}
	if len(noteIDs) > 0 {
		q := fmt.Sprintf(`SELECT id, COALESCE(source_session,'') FROM notes WHERE id IN (%s)`,
			placeholders(len(noteIDs)))
		rows, err := r.db.R().Query(q, toAnyInt64s(noteIDs)...)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var id int64
			var src string
			if err := rows.Scan(&id, &src); err != nil {
				rows.Close()
				return nil, 0, err
			}
			noteSrc[id] = strings.TrimSpace(src)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, 0, err
		}
	}
	sessStarted := map[string]int64{}
	if len(sessIDs) > 0 {
		q := fmt.Sprintf(`SELECT id, started_at FROM sessions WHERE id IN (%s)`, placeholders(len(sessIDs)))
		rows, err := r.db.R().Query(q, toAnyStrings(sessIDs)...)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var id string
			var started int64
			if err := rows.Scan(&id, &started); err != nil {
				rows.Close()
				return nil, 0, err
			}
			sessStarted[id] = started
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, 0, err
		}
	}
	recentCut := store.NowMS() - EchoSessionRecencyMS
	kept := make([]string, 0, len(sids))
	blocked := 0
	for _, sid := range sids {
		if id := noteID(sid); id != 0 {
			if src := noteSrc[id]; src != "" && src == session {
				blocked++
				continue
			}
		} else if !strings.Contains(sid, ":") && sid == session && sessStarted[sid] >= recentCut {
			blocked++
			continue
		}
		kept = append(kept, sid)
	}
	return kept, blocked, nil
}

func toAnyInt64s(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}
