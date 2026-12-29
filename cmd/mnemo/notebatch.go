package main

import (
	"fmt"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 待定笔记批处理（P4，2026-12-26）：`note accept/reject/quote/recheck --batch` 的公共部分。
//
// 纪律（验收口径）：
//   - 批量默认 dry-run（不加 --apply 只打印计划，不写库）；单条命令语义不变；
//   - 写入仍走 acceptNotes 同一核验路径（引文对不上 → 拒绝，--force 才接受且记未核验）；
//   - 批量 --apply 全有或全无：任一条被核验挡下就回滚本次已接受的条目（不留半批）；
//   - 来源会话校验：dry-run 用与 acceptNotes 同一套引文判据预演；
//   - 批量条数受 MNEMO_BATCH_LIMIT 限制（默认 200）；非法值直接报错，不再静默夹成 1。
func batchLimit() (int, error) {
	n, err := envIntChecked("MNEMO_BATCH_LIMIT", 200)
	if err != nil {
		return 0, err
	}
	if n < 1 {
		return 0, fmt.Errorf("MNEMO_BATCH_LIMIT 必须 >= 1，拿到 %d", n)
	}
	return n, nil
}

// batchLimitFor 解析 --batch 下的有效条数上限（verify / quote 用）：
// 未显式给 --limit 时取 MNEMO_BATCH_LIMIT；显式给了就校验 >= 1 且不超过 MNEMO_BATCH_LIMIT
// （flag 帮助承诺「批量模式受 MNEMO_BATCH_LIMIT 限制」）—— 超出直接报错，不静默夹小，
// 否则显式 --limit 会绕过批量上限。
func batchLimitFor(limit int, limitSet bool) (int, error) {
	upper, err := batchLimit()
	if err != nil {
		return 0, err
	}
	if !limitSet {
		return upper, nil
	}
	if limit < 1 {
		return 0, fmt.Errorf("--limit 必须 >= 1，拿到 %d", limit)
	}
	if limit > upper {
		return 0, fmt.Errorf("--batch 条数上限是 MNEMO_BATCH_LIMIT=%d，--limit %d 超出（降 --limit 或调大 MNEMO_BATCH_LIMIT）", upper, limit)
	}
	return limit, nil
}

// pendingIDs 批量入口的默认选择集：pending 队列（按库内顺序，受 limit 限制）。
// limit < 1 不再静默回落（store.ListNotes 会把 <=0 当默认 50 条）：直接报错。
func pendingIDs(db *store.DB, limit int) ([]int64, error) {
	if limit < 1 {
		return nil, fmt.Errorf("批量上限必须 >= 1，拿到 %d", limit)
	}
	pend, err := db.ListNotes("", "", "pending", limit)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(pend))
	for _, n := range pend {
		ids = append(ids, n.ID)
	}
	return ids, nil
}

// previewAccept 批量 dry-run 的预演（与 acceptNotes 同一套引文判据，不写库）。
func previewAccept(db *store.DB, id int64, force bool) (string, bool) {
	n, err := db.NoteByID(id)
	if err != nil {
		return "#" + store.NoteIDStr(id) + " 读取失败: " + err.Error(), false
	}
	if n == nil {
		return "#" + store.NoteIDStr(id) + " 不存在", false
	}
	if n.SourceSession != "" {
		hit, _, err := db.NoteQuoteCheck(n.SourceSession, n.Quote)
		if err != nil {
			return "#" + store.NoteIDStr(id) + " 引文核验失败: " + err.Error(), false
		}
		switch {
		case hit:
			return fmt.Sprintf("#%d 可接受（引文已核对）", id), true
		case force:
			return fmt.Sprintf("#%d 可接受（--force，未核验）", id), true
		case n.Quote == "":
			return fmt.Sprintf("#%d 拒绝：缺来源引文（--force 可接受未核验）", id), false
		default:
			return fmt.Sprintf("#%d 拒绝：引文对不上来源会话（--force 可接受未核验）", id), false
		}
	}
	return fmt.Sprintf("#%d 可接受（无来源会话，无需引文核验）", id), true
}

// noteSnap 批量回滚用的状态快照。
type noteSnap struct {
	state      string
	verifiedAt int64
}

func snapshotNotes(db *store.DB, ids []int64) map[int64]noteSnap {
	out := map[int64]noteSnap{}
	for _, id := range ids {
		if n, err := db.NoteByID(id); err == nil && n != nil {
			out[id] = noteSnap{state: n.State, verifiedAt: n.VerifiedAt}
		}
	}
	return out
}

// rollbackNotes 把快照里的状态写回去（批量失败回滚用），返回恢复条数。
func rollbackNotes(db *store.DB, snaps map[int64]noteSnap, ids []int64) int {
	n := 0
	for _, id := range ids {
		s, ok := snaps[id]
		if !ok {
			continue
		}
		v := s.verifiedAt
		if _, err := db.UpdateNote(id, store.NotePatch{State: s.state, VerifiedAt: &v}); err == nil {
			n++
		}
	}
	return n
}
