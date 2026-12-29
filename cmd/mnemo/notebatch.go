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
func batchLimitChecked() (int, error) {
	n, err := envIntChecked("MNEMO_BATCH_LIMIT", 200)
	if err != nil {
		return 0, err
	}
	if n < 1 {
		return 0, fmt.Errorf("MNEMO_BATCH_LIMIT 必须 >= 1，拿到 %d", n)
	}
	return n, nil
}

// batchLimit 供 int 调用签名用：非法值返回 0 哨兵（不再静默夹成 1），
// 由 pendingIDs 报错，让调用方看到真因。
func batchLimit() int {
	n, err := batchLimitChecked()
	if err != nil {
		return 0
	}
	return n
}

// pendingIDs 批量入口的默认选择集：pending 队列（按库内顺序，受 limit 限制）。
// limit < 1 不再静默回落（store.ListNotes 会把 <=0 当默认 50 条）：直接报错。
func pendingIDs(db *store.DB, limit int) ([]int64, error) {
	if limit < 1 {
		if _, err := batchLimitChecked(); err != nil {
			return nil, err
		}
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
