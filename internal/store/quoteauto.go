package store

import (
	"fmt"
	"strings"
)

// 自动补引文：给"有来源会话、但没引文"的老结论找回它的来源原话。
//
// 为什么值得自动做（2026-12-04 实测）：库里 339 条 accepted 结论属于这一类 —— 它们大多是
// v18 之前 `note propose` 抽出来的，正文本来就是从某条事件里摘的，只是当时没存原话。
// 对这批笔记，"引文"不是要人重新判断的东西，而是**库里已经有的那段原文**：
// 拿正文与会话事件做 bigram 覆盖率，337/339 能找回覆盖 ≥0.9 的那一条。
//
// 纪律：只有覆盖率够高才给引文（默认 0.7）；给的也是事件里的**原文切片**，不是模型生成的话。
// 补引文不改正文、不改状态 —— 它只是把"当初从哪句话来的"记回去。

// QuoteSuggestion 一条"可以补引文"的建议。
type QuoteSuggestion struct {
	NoteID    int64
	SessionID string
	EventID   int64
	Quote     string
	Coverage  float64 // 笔记正文的 bigram 有多大比例出现在这条事件里
	NoteText  string
}

// SuggestQuotes 给没有引文的结论找回来源原话（accepted / provisional / pending）。
//
// pending 也要（2026-12-04）：人过 pending 时最该看到的就是"这条是从哪句话抽出来的" ——
// 有原话就能一眼判真假，没原话只能凭感觉签。补引文不改状态，所以对没生效的笔记也安全。
//
// min: 覆盖率下限（0.7 = 正文里七成的二字组要出现在那条事件里）。低于它的不给 ——
// 硬凑一句"看起来相关"的原话，比没有引文更坏（核验会通过，但核的是错的证据）。
func (d *DB) SuggestQuotes(limit int, min float64) ([]QuoteSuggestion, error) {
	// limit / min 越界不再静默换成默认值（500 / 0.7）：调用方打印的「下限 %.2f」
	// 与实际过滤口径必须一致，否则输出在撒谎。
	if limit < 1 {
		return nil, fmt.Errorf("limit 必须 >= 1，拿到 %d", limit)
	}
	if min <= 0 || min > 1 {
		return nil, fmt.Errorf("min（覆盖率下限）必须在 (0,1] 内，拿到 %g", min)
	}
	notes, err := d.r[0].Query(`SELECT `+noteCols+` FROM notes
		WHERE state IN ('accepted','provisional','pending') AND (quote IS NULL OR quote = '')
		  AND source_session IS NOT NULL AND source_session <> ''
		ORDER BY id LIMIT ?1`, limit)
	if err != nil {
		return nil, err
	}
	var pending []Note
	for notes.Next() {
		var n Note
		var pinned, sf int
		if err := notes.Scan(&n.ID, &n.Project, &n.Scope, &n.Kind, &n.State, &n.Text, &n.Tags, &pinned,
			&n.PrevText, &n.SourceSession, &n.CreatedAt, &n.UpdatedAt, &n.SupersededBy, &n.Importance,
			&n.Quote, &n.VerifiedAt, &sf); err != nil {
			notes.Close()
			return nil, err
		}
		n.Pinned = pinned == 1
		pending = append(pending, n)
	}
	notes.Close()

	// 覆盖率下限在这里统一过滤（不在 bestQuoteFor 里卡：那里要留下 0.01 以上的最高覆盖，
	// 供调用方/诊断看到真实数值）；调用方（CLI 人类可读分支与 --json 分支）不必再筛一遍，
	// 否则两个分支的过滤口径容易走偏（2026-12-29：--json 分支漏筛）。
	var out []QuoteSuggestion
	for _, n := range pending {
		full, ok := d.ResolveSessionID(n.SourceSession)
		if !ok {
			continue
		}
		sug, ok := d.bestQuoteFor(full, n)
		if !ok || sug.Coverage < min {
			continue
		}
		out = append(out, sug)
	}
	return out, nil
}

// bestQuoteFor 在来源会话里找与笔记正文最贴近的一条事件，返回覆盖率最高的原文切片。
func (d *DB) bestQuoteFor(sessionID string, n Note) (QuoteSuggestion, bool) {
	nb := noteBigrams(n.Text)
	if len(nb) == 0 {
		return QuoteSuggestion{}, false
	}
	rows, err := d.r[0].Query(`SELECT id, COALESCE(text,'') FROM events
		WHERE session_id = ?1 AND length(text) BETWEEN 24 AND 4000`, sessionID)
	if err != nil {
		return QuoteSuggestion{}, false
	}
	defer rows.Close()
	var best QuoteSuggestion
	best.NoteID, best.SessionID, best.NoteText = n.ID, sessionID, n.Text
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			return QuoteSuggestion{}, false
		}
		tb := noteBigrams(text)
		if len(tb) == 0 {
			continue
		}
		hit := 0
		for g := range nb {
			if _, ok := tb[g]; ok {
				hit++
			}
		}
		cov := float64(hit) / float64(len(nb))
		if cov > best.Coverage {
			best.EventID, best.Coverage = id, cov
			best.Quote = quoteWindow(text, n.Text)
		}
	}
	if best.Coverage < 0.01 || best.Quote == "" {
		return QuoteSuggestion{}, false
	}
	return best, true
}

// quoteWindow 从事件原文里切出最有代表性的一段（≤200 字符）。
//
// 优先"把笔记正文整句包住"：正文本来就是从这句摘的，引文就该是这句。
// 否则退化成"覆盖最高的开头一段" —— 至少是原话，不是编的。
func quoteWindow(eventText, noteText string) string {
	ev := []rune(strings.Join(strings.Fields(eventText), " "))
	nt := []rune(strings.Join(strings.Fields(noteText), " "))
	// 按 **rune** 切，不是按字节：按字节切会把多字节字符劈开，引文开头变成乱码
	// （第一版就是这个 bug：`ï¿½` 打头，看着像"引文来自别处"）。
	if idx := indexRunes(ev, nt); idx >= 0 {
		pad := (NoteQuoteMaxRunes - len(nt)) / 2
		if pad < 0 {
			pad = 0
		}
		start := idx - pad
		if start < 0 {
			start = 0
		}
		end := start + NoteQuoteMaxRunes
		if end > len(ev) {
			end = len(ev)
		}
		return QuoteTrim(string(ev[start:end]))
	}
	end := NoteQuoteMaxRunes
	if end > len(ev) {
		end = len(ev)
	}
	return QuoteTrim(string(ev[:end]))
}

// indexRunes 在 hay 里找 needle 的起始下标（-1 = 没有）。
func indexRunes(hay, needle []rune) int {
	if len(needle) == 0 || len(needle) > len(hay) {
		return -1
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		match := true
		for j := range needle {
			if hay[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// noteBigrams 笔记正文的二字组（与检索侧同一套切法：去掉空白后按相邻两字切）。
func noteBigrams(s string) map[string]struct{} {
	rs := []rune(strings.Join(strings.Fields(s), ""))
	out := make(map[string]struct{}, len(rs))
	for i := 0; i+1 < len(rs); i++ {
		out[string(rs[i:i+2])] = struct{}{}
	}
	return out
}
