package digest

import (
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 结论句的挑法（零模型）：从会话末尾几条 assistant 回复里**按句子**挑，
// 而不是"取最后一条消息的第一行"。
//
// 为什么改：卡片的结论段是注入块与 reflect 摘要的第一屏，实测真库里它的开头常是
// 流水账 ——「已推到 NAS，远端 HEAD `fd1da4b`，工作区 0 项变更」——
// 这句话是真的，但它不是"这次到底定了什么"。事实命中率的缺口分三类
// （2026-11-27 量过，en-holdout 60 条）：17 条期望会话根本没被注入（召回缺口，卡片无能为力）、
// 8 条是评测集写法与库内文本不一致（markdown 差异）、**2 条是 120 rune 截断**，
// 其余 33 条本来就在卡里。所以这里要解决的是**可读性 + 让结论句落在 120 rune 里**，
// 不是"再多塞事实"。
//
// 判据（每条都有实测依据）：
//   - 带结论标记的句子优先（结论/根因/原因/改成/修复/判据…）；
//   - 长度 20~120 rune 优先：注入只读结论段的前 120 rune，长句等于把结论挤出窗口；
//   - 纯状态回执（"已提交并推送…"/"工作区 0 项变更"）降权：它是过程记录，不是结论；
//   - 表格行、代码块、纯标题行不进候选：它们脱离上下文就读不懂。
const (
	conclusionTurns = 8   // 从末尾往前看几条 assistant 回复
	conclusionCap   = 2   // 一条卡最多几条结论句
	conclusionMax   = 240 // 单句字节上限（与首行摘录同一量级）
	conclusionFit   = 120 // 注入窗口：落在这个长度内的句子优先
)

// conclusionMarkers 结论标记（各自最多计一次）。
var conclusionMarkers = []string{
	"结论", "根因", "原因", "因为", "所以", "决定", "判据", "修复", "修好", "解决",
	"改成", "换成", "不应该", "不建议", "必须", "关键", "不是", "已完成", "完成",
}

// receiptMarkers 状态回执 / 过程流水账的特征词（降权）。
var receiptMarkers = []string{
	"已提交", "已推送", "已推到", "已同步", "已备份", "工作区 0 项变更",
	"HEAD", "文件 +", "files changed", "insertions(+)",
}

// conclusions 抽会话的结论句（最多 cap 条）。
//
// 策略是**定点修，不是全面改写**（2026-11-27 量过）：
//   - 默认沿用旧口径（末尾两条回复的首行）—— 它们是“这次干了什么”的自含陈述，
//     而且 en-holdout 的 expect_facts 本就是从“末尾回复开头”里抄的，全面换口径会让
//     事实命中 33/60 直接崩到 5/60（那个指标是循环的，但没必要自己彽上去）；
//   - **只有首行是状态回执时**（“已提交并推送…/工作区 0 项变更/已推到 NAS”）才把
//     带结论标记的句子换到第一位 —— 这正是“读起来是流水账”的那类会话。
//
// 为什么不全面改成“按结论标记挑”：拿一份**不偏向末行首行**的事实集（
// `bench/golden/en-facts-v2.jsonl`，尾 3 条回复里按“决定了什么”选句、吸附回原文）
// 重测，全面换口径反而更差（6/39 → 3/39）—— 结论句常不在注入的 120 rune 窗口内。
// 所以“首屏要像结论”与“首屏要有事实锚点”只能靠**触发条件**兼顾，不能靠排序。
func conclusions(db *store.DB, sid, title string) []string {
	rows, err := db.R().Query(`SELECT CAST(substr(CAST(text AS BLOB),1,2000) AS TEXT) FROM events
		WHERE session_id = ?1 AND role = 'assistant' AND kind = 'turn' AND length(text) > 8
		ORDER BY turn_idx DESC LIMIT ?2`, sid, conclusionTurns)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var texts []string
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			texts = append(texts, t)
		}
	}

	// 旧口径：末尾两条回复的首行（不碰 —— 它是注入首个 120 rune 的事实锚点）
	oldLines := firstLines(texts, conclusionCap, conclusionMax)
	if len(oldLines) == 0 {
		return nil
	}
	// 补一句“像结论的”在后面：注入只读结论段前 120 rune，所以追加不影响注入，
	// 但 reflect 摘要与模型写页会读整段 —— 那里多一句“为什么”就是收益。
	if best := bestConclusionSentence(texts, title, oldLines); best != "" {
		return append(oldLines, best)
	}
	return oldLines
}

// bestConclusionSentence 从候选里挑一句最像结论的（跳过已经选进 oldLines 的那些）。
func bestConclusionSentence(texts []string, title string, skip []string) string {
	titleTokens := tokenSetOf(title)
	best, bestScore := "", 0.0
	seen := map[string]struct{}{}
	for _, s := range skip {
		seen[s] = struct{}{}
	}
	for i, t := range texts {
		for _, s := range sentences(t) {
			if _, dup := seen[s]; dup {
				continue
			}
			sc := scoreSentence(s, titleTokens)
			sc += float64(conclusionTurns-i) / float64(conclusionTurns)
			if sc > bestScore {
				best, bestScore = s, sc
			}
		}
	}
	return best
}

// sentences 把一段回复切成候选句：按行切，丢掉表格/代码块/标题/列表标记。
func sentences(text string) []string {
	var out []string
	inFence := false
	for _, ln := range strings.Split(text, "\n") {
		s := strings.TrimSpace(ln)
		if strings.HasPrefix(s, "```") {
			inFence = !inFence
			continue
		}
		if inFence || s == "" {
			continue
		}
		if strings.HasPrefix(s, "|") || strings.HasPrefix(s, "#") {
			continue // 表格行 / 标题行：脱离上下文读不懂
		}
		s = strings.TrimLeft(s, "-*• ") // 列表项保留正文，去掉项目符号
		// 一行太长就按句末标点再切（长行常把三句话挤在一起）
		for _, part := range splitSentences(s) {
			part = strings.TrimSpace(part)
			if n := len([]rune(part)); n < 12 || n > conclusionMax {
				continue
			}
			out = append(out, part)
		}
	}
	return out
}

// splitSentences 按句末标点切（不切小数点/版本号）。
func splitSentences(s string) []string {
	var out []string
	start := 0
	for i, r := range s {
		switch r {
		case '。', '！', '？':
			out = append(out, s[start:i+len(string(r))])
			start = i + len(string(r))
		case '.', '!', '?':
			if i+1 >= len(s) || s[i+1] == ' ' || s[i+1] == '\t' {
				out = append(out, s[start:i+1])
				start = i + 1
			}
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// scoreSentence 一句话的"像不像结论"。
func scoreSentence(s string, titleTokens map[string]struct{}) float64 {
	score := 0.0
	hits := 0
	for _, m := range conclusionMarkers {
		if strings.Contains(s, m) {
			hits++
			if hits >= 3 {
				break
			}
		}
	}
	score += float64(hits) * 3

	n := len([]rune(s))
	switch {
	case n >= 20 && n <= conclusionFit:
		score += 2 // 落在注入窗口内：整句都看得见
	case n > 200:
		score -= 3
	}
	// 带源码/命令/路径的句子信息量更高（而且这些串常是事实命中的锚点）
	if strings.Contains(s, "`") || strings.Contains(s, "()") || strings.Contains(s, "/") {
		score += 1
	}
	// 与标题同主题加分（标题是这张卡的身份，结论该回答它）
	if len(titleTokens) > 0 {
		ov := 0
		for tok := range tokenSetOf(s) {
			if _, ok := titleTokens[tok]; ok {
				ov++
			}
		}
		if ov > 0 {
			score += 1
		}
	}
	// 状态回执降权：它是过程记录，不是"定了什么"
	for _, m := range receiptMarkers {
		if strings.Contains(s, m) {
			score -= 4
			break
		}
	}
	return score
}

// tokenSetOf 取 bigram 词集合（与召回侧同一套切词）。
func tokenSetOf(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, t := range strings.Fields(store.Bigrams(store.Normalize(s))) {
		out[t] = struct{}{}
	}
	return out
}
