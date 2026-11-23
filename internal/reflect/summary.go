package reflect

import (
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 抽取式摘要（零模型）：把"散在证据里的结论句"挑 3 条拼到最前面。
//
// 为什么不生成：base 档铁律（reflect 属于基础能力，不该绑死在 API key 上）+
// 页正文的实测（抽取式 1.80 > 模型写 1.60，docs/bench-tuning.md §33）。
// 硬约束：摘要里的**每个字都能在证据里找到原句** —— 这是它敢摆在第一屏的前提，
// 也是"记错了但听起来很确定"这个错的反面。
//
// 为什么按"与查询的重合度"挑而不是按召回分：召回分已经把答案会话排进来了（缺口 100%
// 来自召回本身，§68），这里要解决的是"证据里哪句才是答案"。实测查询词是坏定位器
// （§68 ②：按查询词选段 7/60），所以只做**轻量**排序：重合度 → 召回分 → 原顺序，
// 不替用户判定"哪段是结论段"。
const (
	summaryItems = 3   // 最多拼几条结论句
	summaryRunes = 120 // 单条结论句的 rune 上限（与注入卡的结论段同一个量级）
	summaryDiv   = 4   // 摘要最多占字节预算的 1/4（证据才是本体）
	summaryMin   = 60  // 少于这么多字节就干脆不写摘要
)

// summarize 从证据里抽 3 条结论句，返回带引用的多行文本（空 = 写不出来）。
//
// maxBytes 是给摘要留的预算上限；调用方从总预算里先扣掉它，所以摘要
// 永远挤不掉证据本身（证据裁剪在它之后做）。
func summarize(items []Item, cards map[string]store.Card, qTokens map[string]struct{}, maxBytes int) string {
	if maxBytes < summaryMin {
		return ""
	}
	// 置信闸：至少共享 2 个 bigram 才写摘要（查询只有 1 个 bigram 时退到 1）。
	// 一个 bigram 就能对上的是"必须/什么"这类泛词 —— 实测问
	// `db prune 为什么加 --yes` 抽到的是"沙箱里跑 pnpm build 会失败，构建必须走…"。
	// 与其给一句看起来像结论的废话，不如不给，让人直接看下面带引用的证据。
	minOv := 2
	switch {
	case len(qTokens) == 0: // 空查询：没有可比较的东西，不设闸
		minOv = 0
	case len(qTokens) < 2: // 单个 bigram（如单个词/尖端标识符）：只能对得上 1 个
		minOv = 1
	}
	type cand struct {
		text  string
		ref   string
		ov    int // 结论句本身的重合度（过闸看这个）
		ovAll int // 连标题一起的重合度（排序看这个）
		score float64
	}
	var cands []cand
	for _, it := range items {
		s, ok := conclusionOf(it, cards)
		if !ok {
			continue
		}
		ov := overlapCount(tokenSet(store.Bigrams(store.Normalize(s))), qTokens)
		ovAll := ov + overlapCount(tokenSet(store.Bigrams(store.Normalize(it.Title))), qTokens)
		cands = append(cands, cand{text: s, ref: it.Ref, ov: ov, ovAll: ovAll, score: it.Score})
	}
	// 重合度优先（问"为什么这么定"时，含查询词的结论句就是答案），其次召回分，最后保持原顺序
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].ovAll != cands[j].ovAll {
			return cands[i].ovAll > cands[j].ovAll
		}
		return cands[i].score > cands[j].score
	})

	// 过闸只看**结论句**，不看标题：标题里常带"为什么/怎么"，那是问题的措词，
	// 不是答案的内容（实测：问"沙箱默认是 notify 档"，过闸的是标题共享了"为什么"的
	// 别的页，真正沾边的那个笔记反而排后面）。
	kept := cands[:0]
	for _, c := range cands {
		if c.ov >= minOv {
			kept = append(kept, c)
		}
	}
	cands = kept

	var lines []string
	used := 0
	for _, c := range cands {
		if len(lines) >= summaryItems {
			break
		}
		tail := "（" + c.ref + "）"
		room := maxBytes - used - len(tail) - len("- ")
		if room < 40 {
			break
		}
		text := c.text
		if len(text) > room {
			text = store.TruncateUTF8(text, room)
		}
		line := "- " + strings.TrimSpace(text) + tail
		used += len(line) + 1
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// conclusionOf 取一条证据的结论句（抽取，不生成）：
//   - 会话：优先卡片 digest 的结论段（cards.digest 由零模型的 BuildCard 生成），
//     没有卡就退回提纲里的「结论:」行，再退回正文首句
//   - 笔记/页：正文首句（页正文本身是抽取式的）
func conclusionOf(it Item, cards map[string]store.Card) (string, bool) {
	switch it.Kind {
	case "session":
		if c, ok := cards[it.Session]; ok {
			if s := digestConclusion(c.Digest); s != "" {
				return clipRunes(s, summaryRunes), true
			}
		}
		if s := outlineConclusion(it.Text); s != "" {
			return clipRunes(s, summaryRunes), true
		}
	case "note", "page":
		if s := firstSentence(it.Text); s != "" {
			return clipRunes(s, summaryRunes), true
		}
	}
	if s := firstSentence(it.Text); s != "" {
		return clipRunes(s, summaryRunes), true
	}
	return "", false
}

// digestConclusion 卡片摘要的结论段：`结论:a ; b / 文件:x y / 命令:...` 取第一段并去标签。
func digestConclusion(digest string) string {
	seg := digest
	if i := strings.Index(seg, " / "); i >= 0 {
		seg = seg[:i]
	}
	return stripLabel(seg, "结论", "Conclusion")
}

// outlineConclusion 会话提纲里的「结论:」行（没有卡时的退化路径）。
func outlineConclusion(outline string) string {
	for _, part := range strings.Split(outline, " / ") {
		if s := stripLabel(part, "结论", "Conclusion"); s != part {
			return s
		}
	}
	return ""
}

// stripLabel 去掉 "结论:" / "Conclusion:" 这类一行前缀（中文冒号也认）。
func stripLabel(s string, labels ...string) string {
	s = strings.TrimSpace(s)
	for _, l := range labels {
		for _, sep := range []string{":", "：", ": ", "： "} {
			p := l + sep
			if strings.HasPrefix(s, p) {
				return strings.TrimSpace(s[len(p):])
			}
		}
	}
	return s
}

// firstSentence 正文首句（止于句号/换行；markdown 标题与列表标记先去掉）。
func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	// 页正文常常以 "## 标题" / "- 条目" 开头：标题行不是结论句，跳过它
	for {
		t := strings.TrimSpace(s)
		if !(strings.HasPrefix(t, "#") || strings.HasPrefix(t, ">") ||
			strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ")) {
			s = t
			break
		}
		i := strings.IndexByte(t, '\n')
		if i < 0 {
			// 整段就是一个标题：去掉标记当正文
			s = strings.TrimLeft(t, "#> -–—*")
			break
		}
		s = t[i+1:]
	}
	for i, r := range s {
		switch r {
		case '\n':
			return strings.TrimSpace(s[:i])
		case '。', '！', '？':
			// 中文句末标点就是句末（后面不带空格）；截在它之前，保留标点
			return strings.TrimSpace(s[:i]) + string(r)
		case '.', '!', '?':
			// 英文标点要往后看一个字符：`v1.2` / `1.5 秒` 里的点不算句末
			if i+1 < len(s) {
				if next := s[i+1]; next != ' ' && next != '\n' && next != '\t' {
					continue
				}
			}
			return strings.TrimSpace(s[:i]) + string(r)
		}
	}
	return strings.TrimSpace(s)
}

// clipRunes 按 rune 截断（不在半个汉字上切）。
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
