package store

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// 结论层的"可核验"体检：哪些 accepted 的笔记已经对不上现实。
//
// 为什么需要（2026-12-04）：这套系统的写路径已经很保守（pending 默认 + 引文/来源 + 人工 accept），
// 但**没有任何东西会在结论过期之后把它找出来**。错误记忆最坏的地方不是写错一次，
// 而是错的结论一直以"真值"的形态参与召回 —— 模型照着它做事，然后新的错误又被写成笔记。
//
// 这里只放**机械可判**的检查（不猜）：
//
//	orphan          来源会话没了（forget 软删 / 硬删 / 从未索引）：结论无从核对，也不该再当证据
//	stale-path      结论里写的文件路径在项目目录下已经不存在：这条结论的前提变了
//	unverified      引文没核验过（v18 之前写的，或 --force 接受的）：召回时它和核验过的一样可信
//	quote-mismatch  引文在来源会话里找不到了：决论可能是从别处抽歪的，或来源被改过
//
// 判不了的不进这张表（"这个决定还成立吗"不可机械判，交给 `note review` 抽样问人）。

// NoteIssue 一条可疑结论。
type NoteIssue struct {
	NoteID  int64  `json:"note_id"`
	Project string `json:"project"`
	Kind    string `json:"kind"`
	State   string `json:"state"`
	Text    string `json:"text"`
	Code    string `json:"code"`   // orphan | stale-path
	Detail  string `json:"detail"` // 人话：缺了什么
	Action  string `json:"action"` // 建议的下一步命令
}

// Hard 这条可疑项算不算"对不上现实"（要人处理），还是只是"没核验过"（提示级）。
//
// 为什么必须分开：`unverified` 在 v18 之前写的笔记里是**全量的**（真库 329 条），
// 把它跟 orphan（10 条）/quote-mismatch 混在一张清单里，真正要处理的会被淹掉 ——
// 一份"每条都可疑"的清单等于没有清单。
func (i NoteIssue) Hard() bool { return i.Code != "unverified" }

// AuditNotes 体检结论层，返回可疑清单（只读，不改库）。
//
// 范围：state 为 accepted / provisional 的笔记 —— pending 还没进召回，rejected/superseded
// 已经不参与召回，检它们没有意义（那两张表交给 `note review` 去清）。
//
// root 是"路径类结论按哪个目录解析"（调用方给 cwd 或 --root）。库里的 project 存的是归一化
// 后的短名（`mnemo` 而不是 `/Users/x/mnemo`），所以不能拿它当根 —— 见 missingPaths。
func (d *DB) AuditNotes(limit int, root string) ([]NoteIssue, error) {
	// limit < 1 不再静默回落默认值：调用方拿 0/负数（典型是 --limit 0）时，
	// 它打印/JSON 里的条数会与实际扫描的条数不符。
	if limit < 1 {
		return nil, fmt.Errorf("limit 必须 >= 1，拿到 %d", limit)
	}
	rows, err := d.r[0].Query(`SELECT id, project, kind, state, COALESCE(text,''), COALESCE(source_session,''),
		COALESCE(quote,''), COALESCE(verified_at,0), COALESCE(source_foreign,0)
		FROM notes WHERE state IN ('accepted','provisional')
		ORDER BY COALESCE(updated_at,0) DESC LIMIT ?1`, limit)
	if err != nil {
		return nil, err
	}
	type row struct {
		id         int64
		project    string
		kind       string
		state      string
		text       string
		session    string
		quote      string
		verifiedAt int64
		foreign    int
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.project, &r.kind, &r.state, &r.text, &r.session, &r.quote,
			&r.verifiedAt, &r.foreign); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []NoteIssue
	for _, r := range all {
		add := func(code, detail, action string) {
			out = append(out, NoteIssue{
				NoteID: r.id, Project: r.project, Kind: r.kind, State: r.state,
				Text: r.text, Code: code, Detail: detail, Action: action,
			})
		}
		// ① 来源会话还在吗
		//
		// 跨机同步来的结论（source_foreign=1）跳过这一项：来源在**别的机器**上是设计使然
		// （sync 只搬结论层），把它报成 orphan 等于让对端记忆每次体检都上一张黑名单。
		if r.session != "" && r.foreign == 0 {
			// 会话 id 可能是八位短写（`--session 01a0004f`）：按前缀补齐再判，否则一批假 orphan
			full, found := d.ResolveSessionID(r.session)
			if found {
				r.session = full
			}
			if !found {
				add("orphan", "来源会话 "+shortSID(r.session)+" 不存在（忘了或从未索引）",
					"mnemo note state "+itoa64(r.id)+" rejected  # 结论无从核对；确实要留就把来源补上")
			} else if r.quote == "" {
				// 有来源、没引文：机器没法判断这句结论是不是从会话里抽歪的（v18 之前写的都在这一类）
				add("unverified", "没有来源引文（无法核对结论是否抽歪）",
					"补引文后重跑：mnemo note edit "+itoa64(r.id)+" --quote '来源那句原话'")
			} else if hit, _, err := d.NoteQuoteCheck(r.session, r.quote); err == nil && !hit {
				add("quote-mismatch", "引文在来源会话里找不到了（结论可能来自别处，或来源被改过）",
					"核对后：mnemo note edit "+itoa64(r.id)+" --quote '…'，或 mnemo note state "+itoa64(r.id)+" rejected")
			} else if r.verifiedAt == 0 {
				add("unverified", "引文对得上但没核验过（--force 接受或 v18 之前写的）",
					"重新核验：mnemo note verify --recheck 会写回 verified_at")
			}
		}
		// ② 结论里写的路径还在吗（只有项目目录还活着时才判 —— 目录没了不等于结论错）
		if missing := d.missingPaths(noteRoot(root, r.project), r.text); len(missing) > 0 {
			add("stale-path", "路径不存在："+strings.Join(missing, "、"),
				"确认后：mnemo note edit "+itoa64(r.id)+" --text '…'，或 mnemo note state "+itoa64(r.id)+" rejected")
		}
	}
	return out, nil
}

// pathToken 路径样式的词：带 "/" 且最后一段有扩展名（`docs/x.md`、`internal/store/notes.go`）。
//
// 为什么要求扩展名：`127.0.0.1:18201`、`2026-12-04`、"a/b 两种方案"这类不是路径，
// 误报会让整张清单不可信（这个仓库对"假数字/假告警"的容忍度是零）。
// 允许中文：这个仓库的文件名大量是中文（`docs/架构-档位边界.md`），只认 ASCII 会漏掉一半。
// 扩展名必须**以字母开头**：否则 `1.6/1.8/2.0`（一组数字）与 `127.0.0.1`（端口）都会被当成路径。
var pathToken = regexp.MustCompile(`[\p{L}\p{N}_.\-]+(?:/[\p{L}\p{N}_.\-]+)+\.[A-Za-z][A-Za-z0-9]{0,7}\b`)

// noteRoot 这条结论的路径该按哪个目录解析。
//
// 库里的 project 是归一化后的短名（`mnemo`），所以"该不该用调用方的 root"要看它对不对得上：
//
//	project 是绝对路径且存在（scope=repo 的仓库记忆）→ 就用它，最准
//	project == root 的目录名（同一项目）→ 用 root
//	都对不上 → 空：这条结论属于别的项目，用当前目录判它的路径必然全是假告警
//
// 2026-12-04 真库实测：不区分这一层时 47 条 stale-path 里绝大多数是"别的仓库的路径"，
// 55 条假告警会让整张清单失去可信度。
func noteRoot(root, project string) string {
	project = strings.TrimSpace(project)
	if strings.HasPrefix(project, "/") {
		if fi, err := os.Stat(project); err == nil && fi.IsDir() {
			return project
		}
		return ""
	}
	root = strings.TrimSpace(root)
	// project 为空或 "*"（`note add` 不指定项目时的默认）：这条结论不属于任何仓库，
	// 用当前目录去判它的路径只会把"别的仓库的文件"报成不存在 —— 只留文档层索引那一路。
	if root == "" || project == "" || project == "*" {
		return ""
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return ""
	}
	if strings.EqualFold(project, filepath.Base(root)) {
		return root
	}
	return ""
}

// missingPaths 结论里提到、但**两个地方都找不到**的路径。
//
// 两个地方是有意并列的，因为结论里的路径本来就有两种来路：
//
//	① 当前目录（root，通常是调用方所在的项目）：能 os.Stat 就是"还在"
//	② 文档层索引（docs.rel）：跨机器同步过来的结论，路径在另一台机器的仓库里，
//	   但这台机器索引过同一份仓库时 rel 还是对得上的
//
// 两边都无从判断时**返回空**（不猜）：项目目录不在本机、文档层也没索引过，报出来只会是噪声。
func (d *DB) missingPaths(root, text string) []string {
	root = strings.TrimSpace(root)
	rootOK := false
	if root != "" {
		if fi, err := os.Stat(root); err == nil && fi.IsDir() {
			rootOK = true
		}
	}
	if !rootOK {
		// 没有可绑定的根目录：这条结论的路径无从定位（属于别的仓库/跨机同步过来的），
		// 判它必然全是假告警。文档层索引只在**已经绑定了根**时用来兜底。
		return nil
	}
	docRows := 0
	_ = d.r[0].QueryRow(`SELECT COUNT(*) FROM docs LIMIT 1`).Scan(&docRows)

	seen := map[string]bool{}
	var missing []string
	for _, loc := range pathToken.FindAllStringIndex(text, -1) {
		// 绝对路径 / 家目录 / Windows 盘符不判：它们要么是临时文件，要么在别的机器上必然不存在。
		// 正则本身不吞前导 "/"，所以要看前一个字符（`/tmp/x.md` 会匹配成 `tmp/x.md`）。
		if loc[0] > 0 {
			switch text[loc[0]-1] {
			case '/', '~', '\\', ':':
				continue
			}
		}
		p := strings.TrimPrefix(text[loc[0]:loc[1]], "./")
		if seen[p] {
			continue
		}
		seen[p] = true
		found := false
		if rootOK {
			if _, err := os.Stat(filepath.Join(root, p)); err == nil {
				found = true
			}
		}
		if !found && docRows > 0 && len(p) >= 4 {
			var n int
			// rel 是**相对文档根**的路径（索引时根可能比仓库深也可能浅），所以两个方向都认：
			// rel 更长（`docs/x.md` vs 索引里的 `a/docs/x.md`）或更短（索引在仓库根、结论只写了文件名）。
			// 宁可静音也不误报：这一路只用来"少报一条"，判错的方向是多认一个存在的文件。
			if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM docs
				WHERE rel = ?1 OR rel LIKE '%/' || ?1 OR ?1 LIKE '%/' || rel`, p).Scan(&n); err == nil && n > 0 {
				found = true
			}
		}
		if !found {
			missing = append(missing, p)
		}
		if len(missing) >= 3 { // 一条结论列一堆路径时只报前三个
			break
		}
	}
	return missing
}

// MarkPagesStaleBySession 结论被取代/作废后，把"把这个会话当成员"的页标脏。
//
// 为什么按会话、不按笔记：页没有"引用笔记"的边（页成员是会话），而页正文常常转述会话里的结论 ——
// 结论变了，页就该重看。这里**只标脏、不重建**：重建会把人工写的正文换成抽取式（文档里早有提醒），
// 该由人决定什么时候重跑 `mnemo page build`。
func (d *DB) MarkPagesStaleBySession(sessionID string) (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0, nil
	}
	res, err := d.w.Exec(`UPDATE pages SET stale = 1 WHERE stale = 0 AND id IN (
		SELECT page_id FROM page_sessions WHERE session_id = ?1)`, sessionID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func shortSID(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:8] + "…"
}

// MarkNotesVerified 把引文核对通过的笔记标成"已核验"（写 verified_at = now）。
//
// 用途：`mnemo note verify --recheck` —— 它不改正文、不改状态，只把"核对过"这件事记下来，
// 好让"这条结论多久没核对过"成为一个可查的数（召回侧将来要靠它判断新鲜度）。
func (d *DB) MarkNotesVerified(ids []int64) (int, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	if len(ids) == 0 {
		return 0, nil
	}
	now := NowMS()
	n := 0
	for _, id := range ids {
		res, err := d.w.Exec(`UPDATE notes SET verified_at = ?1 WHERE id = ?2 AND state IN ('accepted','provisional')`, now, id)
		if err != nil {
			return n, err
		}
		if k, err := res.RowsAffected(); err == nil && k > 0 {
			n += int(k)
		}
	}
	return n, nil
}

// NoteQuoteOK 这条笔记的引文是否能在来源会话里找到（给 --recheck 用；没有引文/没有来源返回 false）。
func (d *DB) NoteQuoteOK(id int64) (bool, error) {
	n, err := d.NoteByID(id)
	if err != nil || n == nil {
		return false, err
	}
	if n.SourceSession == "" || n.Quote == "" {
		return false, nil
	}
	hit, _, err := d.NoteQuoteCheck(n.SourceSession, n.Quote)
	return hit, err
}

// RecheckQuotes 重跑一遍引文核验：引文逐字命中的标成已核验，返回 (标了几条, 相关 id)。
//
// 不做"对不上就作废"：引文对不上有很多原因（来源事件被编辑过、结论是后来改写的），
// 自动降级会把"人写的正确结论"误杀。这一步只负责把"核对过"记下来，作废仍是人的决定。
func (d *DB) RecheckQuotes(limit int) (int, []int64, error) {
	if limit < 1 {
		return 0, nil, fmt.Errorf("limit 必须 >= 1，拿到 %d", limit)
	}
	// accepted 与 provisional 都要核：provisional 也以半权重参与召回，引文对不上同样是隐患。
	notes, err := d.ListNotes("", "", "accepted", limit)
	if err != nil {
		return 0, nil, err
	}
	if prov, perr := d.ListNotes("", "", "provisional", limit); perr == nil {
		notes = append(notes, prov...)
	}
	var okIDs []int64
	for _, n := range notes {
		if n.SourceSession == "" || n.Quote == "" {
			continue
		}
		hit, _, err := d.NoteQuoteCheck(n.SourceSession, n.Quote)
		if err != nil {
			return 0, nil, err
		}
		if hit {
			okIDs = append(okIDs, n.ID)
		}
	}
	n, err := d.MarkNotesVerified(okIDs)
	return n, okIDs, err
}
