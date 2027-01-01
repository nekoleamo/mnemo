package store

import (
	"database/sql"
)

// Forget 层的两档语义（隐私是开源记忆产品的硬需求，不能只有"删库重来"）：
//
//	软删：留下行与 deleted_at，所有读路径立刻看不见它；可以人工回滚。
//	硬删：连正文一起删（events / blobs / 笔记正文），库文件里不再有这段文本。
//
// 为什么默认软删：索引是游标驱动的，把行删掉后下一次 `mnemo index` 可能会把它重新
// 写回来（会话文件还在盘上）；软删留了"这个 id 被忘掉"的事实，读路径统一按它过滤。
// 真要清文本就 --hard，并且明白"源文件还在，改文件或换游标才会彻底断源"。

// ForgetSession 忘掉一个会话。返回受影响的 events 行数（软删恒为 0）。
//
// 软删只写 deleted_at；硬删按 FK 级联带走 events / event_blobs / session_queries /
// session_vectors / cards（schema 里都是 ON DELETE CASCADE），**并且**手工清掉三处
// 没有 FK 或不在级联链上的派生残留（2026-11-25 补）：
//
//	page_sessions   没有 FK 的成员表：不删就是孤儿行（页“还记得”这个会话）
//	pages/revisions 派生页正文里是人能读的会话摘录 —— 级联管不到，必须拔
//	inject_log      记录了“哪轮注入过哪些条目”，按 session_id 删
//	notes           从该会话提取的结论（source_session 无 FK）：非 pinned 直接删，
//	                pinned（人确认过）保留正文但断源 + 退回 pending 让人再看一眼
//
// 为什么要在 store 层一次做完而不留给调用方：隐私命令只有一个调用点，但“忘了”的语义
// 是“这段文本从库里消失”——少清一张表，用户就得到一个“看起来忘了”的库。
type ForgetReport struct {
	Session      string `json:"session"`
	Hard         bool   `json:"hard"`
	Events       int64  `json:"events"`
	Blobs        int64  `json:"blobs"`
	Cards        int64  `json:"cards"`
	Queries      int64  `json:"synth_queries"`
	Vectors      int64  `json:"vectors"`
	PageMembers  int64  `json:"page_members"`
	PagesDeleted int64  `json:"pages_deleted"`
	PagesStale   int64  `json:"pages_stale"`
	PageRevs     int64  `json:"page_revisions"`
	InjectLogs   int64  `json:"inject_logs"`
	NotesDeleted int64  `json:"notes_deleted"`
	NotesPinned  int64  `json:"notes_pinned"`
	FactsDeleted int64  `json:"facts_deleted"`
}

func (d *DB) ForgetSession(id string, hard bool) (ForgetReport, error) {
	rep := ForgetReport{Session: id, Hard: hard}
	if d.w == nil {
		return rep, ErrReadOnly
	}
	if !hard {
		res, err := d.w.Exec(`UPDATE sessions SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL`, NowMS(), id)
		if err != nil {
			return rep, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return rep, sql.ErrNoRows
		}
		return rep, nil
	}
	tx, err := d.w.Begin()
	if err != nil {
		return rep, err
	}
	defer tx.Rollback()
	if err := tx.QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ?1`, id).Scan(&rep.Events); err != nil {
		return rep, err
	}

	// 1) 派生页：先记下哪些页把它当成员，再摘成员
	var pageIDs []int64
	rows, err := tx.Query(`SELECT page_id FROM page_sessions WHERE session_id = ?1`, id)
	if err != nil {
		return rep, err
	}
	for rows.Next() {
		var pid int64
		if err := rows.Scan(&pid); err != nil {
			rows.Close()
			return rep, err
		}
		pageIDs = append(pageIDs, pid)
	}
	rows.Close()
	if res, err := tx.Exec(`DELETE FROM page_sessions WHERE session_id = ?1`, id); err != nil {
		return rep, err
	} else if n, _ := res.RowsAffected(); n > 0 {
		rep.PageMembers = n
	}
	for _, pid := range pageIDs {
		var left int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM page_sessions WHERE page_id = ?1`, pid).Scan(&left); err != nil {
			return rep, err
		}
		if left == 0 {
			// 没有成员的页就是伪页（下钻不到任何会话），整页删（revisions 级联）
			if _, err := tx.Exec(`DELETE FROM pages WHERE id = ?1`, pid); err != nil {
				return rep, err
			}
			rep.PagesDeleted++
			continue
		}
		// 还有别的成员：正文里可能引用了被忘掉的会话，标过期让维护重算；
		// 同时把 revisions 一起删 —— 历史版本里的摘录同样是在“记着”这段文本。
		if _, err := tx.Exec(`UPDATE pages SET stale = 1 WHERE id = ?1`, pid); err != nil {
			return rep, err
		}
		rep.PagesStale++
		if res, err := tx.Exec(`DELETE FROM page_revisions WHERE page_id = ?1`, pid); err != nil {
			return rep, err
		} else if n, _ := res.RowsAffected(); n > 0 {
			rep.PageRevs += n
		}
	}

	// 2) 注入记账（items_json 里有“注入了哪些条目”）
	if res, err := tx.Exec(`DELETE FROM inject_log WHERE session_id = ?1`, id); err != nil {
		return rep, err
	} else if n, _ := res.RowsAffected(); n > 0 {
		rep.InjectLogs = n
	}

	// 3) 派生笔记：非 pinned 删，pinned 保留正文但断源 + 退回 pending
	// 笔记里的来源会话可能是**八位短写**（`--session 01a0004f`）：只按全等删会留下孤儿
	// ——它记着的会话已经没了，而它自己还以为有出处（`note verify` 会报 orphan，召回侧降权也会误伤）。
	//
	// P5① 同类位置（2026-12-31）：硬删绕过 DeleteNote，必须同事务写墓碑（只落 hash 不落正文），
	// 否则对端下一次同步会把这些被忘掉的结论复活。
	if notes, err := notesToForget(tx, id); err != nil {
		return rep, err
	} else {
		for _, n := range notes {
			if err := tombstoneNoteTx(tx, n.Project, n.Kind, n.Text, NowMS()); err != nil {
				return rep, err
			}
		}
	}
	if res, err := tx.Exec(`DELETE FROM notes WHERE pinned = 0
		AND (source_session = ?1 OR (length(source_session) >= 8 AND ?1 LIKE source_session || '%'))`, id); err != nil {
		return rep, err
	} else if n, _ := res.RowsAffected(); n > 0 {
		rep.NotesDeleted = n
	}
	// pinned 的保留正文，但也要**断源**（短 id 同样要认，否则它继续指着一个已不存在的会话）
	if res, err := tx.Exec(`UPDATE notes SET source_session = NULL, state = 'pending', updated_at = ?1
		WHERE source_session = ?2 OR (length(source_session) >= 8 AND length(source_session) < length(?2)
		    AND ?2 LIKE source_session || '%')`, NowMS(), id); err != nil {
		return rep, err
	} else if n, _ := res.RowsAffected(); n > 0 {
		rep.NotesPinned = n
	}

	// 3.5) 事实层：这个会话产出的事实一起删（它记的是"这段对话里的状态"，
	// 原文都没了还留着结论就是无源之水）。不做 pinned 例外 —— facts 没有人工编辑路径。
	if res, err := tx.Exec(`DELETE FROM facts WHERE session_id = ?1`, id); err != nil {
		return rep, err
	} else if n, _ := res.RowsAffected(); n > 0 {
		rep.FactsDeleted = n
	}

	// 4) 事件与正文。显式删事件：级联对 events 是“删会话时带走事件”，但 blob 挂在 event 上，
	//    依赖两级级联在部分 SQLite 构建里并不可靠，逐表删更可预测。
	if res, err := tx.Exec(`DELETE FROM event_blobs WHERE event_id IN (SELECT id FROM events WHERE session_id = ?1)`, id); err != nil {
		return rep, err
	} else if n, _ := res.RowsAffected(); n > 0 {
		rep.Blobs = n
	}
	// events_cjk 是 contentless FTS5（schema v4）：删事件**不会**自动带走它，得先按同一批 id 清掉，
	// 否则索引里会留幽灵行（只能靠 integrity-check 发现，见 cjk_index_test.go）。
	if _, err := tx.Exec(`DELETE FROM events_cjk WHERE rowid IN (SELECT id FROM events WHERE session_id = ?1)`, id); err != nil {
		return rep, err
	}
	if _, err := tx.Exec(`DELETE FROM events WHERE session_id = ?1`, id); err != nil {
		return rep, err
	}
	// cards / session_queries / session_vectors 靠 ON DELETE CASCADE 带走；先数一遍好报告
	for _, q := range []struct {
		tbl string
		dst *int64
	}{
		{"cards", &rep.Cards},
		{"session_queries", &rep.Queries},
		{"session_vectors", &rep.Vectors},
	} {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM `+q.tbl+` WHERE session_id = ?1`, id).Scan(q.dst); err != nil {
			return rep, err
		}
	}
	res, err := tx.Exec(`DELETE FROM sessions WHERE id = ?1`, id)
	if err != nil {
		return rep, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return rep, sql.ErrNoRows
	}
	return rep, tx.Commit()
}

// notesToForget 列出 ForgetSession 硬删会删掉的那批非 pinned 笔记（写墓碑用）。
// 条件必须与下面的 DELETE 逐字一致（含八位短写会话 id 的 LIKE 口径）。
func notesToForget(tx *sql.Tx, sessionID string) ([]Note, error) {
	rows, err := tx.Query(`SELECT project, kind, text FROM notes WHERE pinned = 0
		AND (source_session = ?1 OR (length(source_session) >= 8 AND ?1 LIKE source_session || '%'))`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Note
	for rows.Next() {
		var n Note
		if err := rows.Scan(&n.Project, &n.Kind, &n.Text); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ForgetNote 忘掉一条笔记。
//
// 软删走 state='rejected' 而不是新增列：召回只读 state='accepted'，rejected 本来就是
// "这条不要用"的既有表达，还保留了审计痕迹。硬删把正文从库里去掉。
func (d *DB) ForgetNote(id int64, hard bool) error {
	if d.w == nil {
		return ErrReadOnly
	}
	if hard {
		// 硬删走 deleteNoteAt：同一事务里写墓碑（只落认领键 hash，不落正文），
		// 否则对端同步会把这条复活。
		ok, err := d.deleteNoteAt(id, NowMS())
		if err != nil {
			return err
		}
		if !ok {
			return sql.ErrNoRows
		}
		return nil
	}
	res, err := d.w.Exec(`UPDATE notes SET state = 'rejected', updated_at = ?1 WHERE id = ?2 AND state <> 'rejected'`, NowMS(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ForgetDoc 忘掉一份外部文档（索引里的文件）。
//
// 文档层没有软删的意思：它只是用户仓库文件的一份检索副本，删索引行即可；
// 源文件还在盘上，下一次 `maintain` 会重新收进来 —— 真想彻底不见，删文件或摘掉根目录。
func (d *DB) ForgetDoc(id int64, hard bool) (ok bool, err error) {
	if d.w == nil {
		return false, ErrReadOnly
	}
	tx, err := d.w.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM doc_chunks WHERE doc_id = ?1`, id); err != nil {
		return false, err
	}
	res, err := tx.Exec(`DELETE FROM docs WHERE id = ?1`, id)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	return true, tx.Commit()
}
