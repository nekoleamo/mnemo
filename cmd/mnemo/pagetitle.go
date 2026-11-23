package main

import (
	"sort"
	"strings"
	"unicode"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 页标题：**抽取式短语**，不是"用户当时怎么问的"。
//
// 为什么改：`page ls` 里的簇页标题原来直接取簇内最像的那条合成问，
// 于是标题长成「翻一下以前的记录，看看我当时选的具体是哪个版」—— 那是**问法**，
// 不是**主题**。人扫列表时想知道"这页讲什么"，句子形态反而更难读。
//
// 材料与顺序（全零模型、确定性，同一簇永远算出同一标题）：
//  1. 成员会话标题的**公共长短语**（重复出现的模板 = 这一簇真在干同一件事）
//  2. 簇关键词（`clusterTitle` 的 IDF 词表）里清洗后的标识符，尽量还原原词形
//  3. 都抽不到 → 返回空，调用方回退旧行为（合成问 / bigram 拼串）
//
// 注意：簇页（source=cluster）**不参与召回打分**（见 internal/retrieve/pages.go），
// 所以改标题不影响全量评测集，只影响列表/页内可读性与 `pages_fts` 的候选集。

// pageTitleMaxRunes 标题上限：列表一屏能扫完，太长的短语反而没人读。
const pageTitleMaxRunes = 40

// extractivePageTitle 生成抽取式页标题；抽不到返回 ""（调用方回退）。
func extractivePageTitle(db *store.DB, c clusterForPage) string {
	titles := make([]string, 0, len(c.Sessions))
	for _, sid := range c.Sessions {
		t, _ := sessionBrief(db, sid)
		if s := titleNormalize(t); s != "" {
			titles = append(titles, s)
		}
	}
	parts := make([]string, 0, 3)
	pn := projectName(c.Project)
	for _, p := range sharedPhrases(titles) {
		// 短语就是项目名（`harness` / `mnemo`）时没信息量：项目名等下会前置
		if pn != "" && pn != "*" && (strings.EqualFold(p, pn) || strings.Contains(strings.ToLower(pn), strings.ToLower(p))) {
			continue
		}
		parts = append(parts, p)
		break
	}
	for _, w := range titleKeywords(c.Keywords, titles, pn) {
		if len(parts) >= 3 {
			break
		}
		if strings.Contains(strings.ToLower(strings.Join(parts, " ")), strings.ToLower(w)) {
			continue // 短语里已经含这个词，别重复
		}
		parts = append(parts, w)
	}
	if len(parts) == 0 {
		return ""
	}
	// 只剩一个词且又短又不是复合词（`Windows` / 单一专名）时信息量不够，交给回退
	if len(parts) == 1 && len([]rune(parts[0])) < 4 && !strings.Contains(parts[0], "-") {
		return ""
	}
	if n := projectName(c.Project); n != "" && n != "*" && !containsFoldAll(parts, n) {
		parts = append([]string{n}, parts...)
	}
	// 超长就**按词砍**，不要用字符截断（列表里留着 `…` 比少一个词更碍眼）
	for len(parts) > 1 && len([]rune(strings.Join(parts, " · "))) > pageTitleMaxRunes {
		parts = parts[:len(parts)-1]
	}
	return strings.Join(parts, " · ")
}

func containsFoldAll(parts []string, w string) bool {
	lw := strings.ToLower(w)
	for _, p := range parts {
		if strings.Contains(strings.ToLower(p), lw) {
			return true
		}
	}
	return false
}

// titleNormalize 把会话标题里"与主题无关的部分"抹平：模板前缀、markdown 记号、路径。
//
// 路径改成末段（去扩展名）很关键：一簇会话常常都在读同一个文件，
// 原样保留路径会把公共短语吃掉（`~/proj/docs/2026-…/some-long-name.md`
// 的公共部分比"方案名"长得多，但后者才是主题）。
func titleNormalize(s string) string {
	s = strings.TrimSpace(s)
	s = strings.NewReplacer("**", "", "__", "", "`", "", "\n", " ", "\t", " ").Replace(s)
	for {
		trimmed := strings.TrimSpace(s)
		cut := ""
		for _, p := range []string{"Task:", "task:", "TASK:", "你是", "帮我", "请帮我", "请", "给我", "现在", "继续", "确认一下", "检查一下", "分析一下", "读 ", "读~", "看 ", "看一下"} {
			if strings.HasPrefix(trimmed, p) {
				cut = p
				break
			}
		}
		if cut == "" {
			s = trimmed
			break
		}
		s = strings.TrimSpace(strings.TrimPrefix(trimmed, cut))
	}
	s = collapsePathSegments(s)
	return collapseSpaces(s)
}

// collapsePathSegments 把路径/文件名压成末段（去扩展名）。
//
// 按**空格切词**而不是按字符扫：路径里可以嵌中文目录（`22-记忆系统开源`），
// 按字符扫会把中文当成非路径字符，切开之后拼回去就是一堆碎片。
func collapsePathSegments(s string) string {
	fields := strings.Fields(s)
	for i, f := range fields {
		if !strings.Contains(f, "/") {
			continue
		}
		f = f[strings.LastIndex(f, "/")+1:]
		fields[i] = stripExt(f)
	}
	return strings.TrimSpace(strings.Join(fields, " "))
}

var titleExts = []string{".jsonl", ".json", ".md", ".go", ".ts", ".tsx", ".js", ".py", ".sh", ".db", ".txt", ".yaml", ".yml", ".toml"}

func stripExt(s string) string {
	low := strings.ToLower(s)
	for _, e := range titleExts {
		if strings.HasSuffix(low, e) && len(s) > len(e) {
			return s[:len(s)-len(e)]
		}
	}
	return s
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// titleNoise 关键词清洗的噪声表：这些词在全库标题里到处都有，当页标题等于没写。
var titleNoise = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`agent agents user users task tasks working documents document
		local global error errors failed fail load update mode todo fixed https http json yaml md go ts
		py sh db txt html css api url id ok now new old true false null none
		pi extension extensions token plan`) {
		titleNoise[w] = true
	}
}

// titleKeywords 簇关键词 → 可读词（清洗 + 还原原词形），最多 3 个。
//
// "还原原词形"是指 `defaultmodel` 在成员标题里写作 `defaultModel` 时用后者 ——
// 一个字母的大小写就是"这是个人写的配置项"和"这是机器拼的 token"的差别。
func titleKeywords(keywords string, titles []string, project string) []string {
	var out []string
	for _, raw := range strings.Fields(keywords) {
		k := strings.TrimSpace(raw)
		if !titleKeywordOK(k) {
			continue
		}
		if project != "" && project != "*" && (strings.EqualFold(k, project) || strings.Contains(strings.ToLower(project), strings.ToLower(k))) {
			continue // 项目名会前置，不要重复（`harness` 之于 `demo-repo`）
		}
		w := originalCase(k, titles)
		dup := false
		for _, o := range out {
			if strings.EqualFold(o, w) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		out = append(out, w)
		if len(out) >= 3 {
			break
		}
	}
	return out
}

func titleKeywordOK(k string) bool {
	if k == "" {
		return false
	}
	low := strings.ToLower(k)
	if titleNoise[low] {
		return false
	}
	if strings.ContainsAny(k, "/\\|{}[]<>`$@") || strings.Contains(k, ".") || strings.Contains(k, ":") {
		return false
	}
	r := []rune(k)
	if len(r) < 2 {
		return false
	}
	ascii, digits := true, 0
	for _, c := range r {
		if c >= '0' && c <= '9' {
			digits++
		} else if c > 127 {
			ascii = false
		}
	}
	if ascii && (digits == len(r) || len(r) < 4) {
		return false // 纯数字 / 太短的西文（ok、27b）
	}
	if !ascii && len(r) < 2 {
		return false
	}
	return true
}

// originalCase 在成员标题里找这个词的原样写法（大小写敏感优先，找不到返回原词）。
func originalCase(k string, titles []string) string {
	low := strings.ToLower(k)
	for _, t := range titles {
		tl := strings.ToLower(t)
		for idx := 0; ; {
			p := strings.Index(tl[idx:], low)
			if p < 0 {
				break
			}
			start := idx + p
			end := start + len(low)
			// 必须是词边界，否则 `go` 会命中 `google`
			beforeOK := start == 0 || !isASCIIWord(t[start-1])
			afterOK := end >= len(t) || !isASCIIWord(t[end])
			if beforeOK && afterOK {
				return t[start:end]
			}
			idx = start + 1
		}
	}
	return k
}

func isASCIIWord(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// sharedPhrases 成员标题的公共长短语（≥ 半数成员出现，且出现在词边界上）。
//
// 只取"极大"短语（不是别的候选的子串），并按覆盖成员数排序：
// 覆盖广说明它真是这一簇的共同主题，而不是两条会话碰巧都提到的东西。
func sharedPhrases(titles []string) []string {
	if len(titles) < 2 {
		return nil
	}
	need := len(titles) / 2
	if need < 2 {
		need = 2
	}
	type cand struct {
		s string
		n int
	}
	seen := map[string]int{}
	for i := 0; i < len(titles); i++ {
		for j := i + 1; j < len(titles); j++ {
			c := strings.TrimSpace(longestCommonSubstring(titles[i], titles[j]))
			if c == "" {
				continue
			}
			for _, part := range strings.FieldsFunc(c, func(r rune) bool { return strings.ContainsRune("，。；、！？,;!?", r) }) {
				part = strings.TrimSpace(part)
				if _, ok := seen[part]; ok {
					continue
				}
				seen[part] = 0
			}
		}
	}
	var cands []cand
	for p := range seen {
		if !phraseShapeOK(p) {
			continue
		}
		n := 0
		for _, t := range titles {
			if phraseAtBoundary(t, p) {
				n++
			}
		}
		if n < need {
			continue
		}
		cands = append(cands, cand{p, n})
	}
	// 去子串：`Windows端推送` 与 `拉取Windows端推送` 同时出现时只留覆盖更广/更长的那个
	keep := cands[:0]
	for _, a := range cands {
		sub := false
		for _, b := range cands {
			if a.s == b.s || len([]rune(b.s)) <= len([]rune(a.s)) {
				continue
			}
			if strings.Contains(b.s, a.s) && b.n >= a.n {
				sub = true
				break
			}
		}
		if !sub {
			keep = append(keep, a)
		}
	}
	sort.Slice(keep, func(i, j int) bool {
		if keep[i].n != keep[j].n {
			return keep[i].n > keep[j].n
		}
		li, lj := len([]rune(keep[i].s)), len([]rune(keep[j].s))
		if li != lj {
			return li > lj
		}
		return keep[i].s < keep[j].s
	})
	out := make([]string, 0, len(keep))
	for _, c := range keep {
		p := cleanPhrase(c.s)
		if len([]rune(p)) < 4 || phraseNoisy(p) || !phraseReadable(p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// cleanPhrase 去掉短语两端的标点/装饰，并砍掉"半句残渣"。
//
// LCS 的公共部分常常落在句子中间：`→ bash <命令>`、`根据 https:…`、
// `并说出 defaultModel 的值`。这类残渣留在标题里比原来的问句更差，宁可丢掉这个短语。
func cleanPhrase(s string) string {
	s = strings.Trim(s, " ，。,:：;；()（）[]【】\"'`*#-_\u3000")
	// `demo-repo 的 CI` → `demo-repo`：带“的”的尾巴是半句残渣
	for _, cut := range []string{" 的 ", " 的", "的 "} {
		if i := strings.Index(s, cut); i > 3 {
			s = s[:i]
			break
		}
	}
	for _, p := range []string{"用", "把", "给", "并", "同时", "根据", "然后", "并且", "所以", "因此", "比如", "例如", "但是", "而且", "如果", "因为", "由于", "以及", "还有", "其实", "这里", "那里"} {
		s = strings.TrimPrefix(s, p)
	}
	// 短语里带着文件名时只留主干（`skillhub.md` → `skillhub`）
	fs := strings.Fields(s)
	for i, f := range fs {
		fs[i] = stripExt(f)
	}
	s = strings.Join(fs, " ")
	for _, suf := range []string{"的值", "的方法", "的情况", "的问题", "的内容", "的吗", "的呢", "的呀", "并说出", "并整合", "并确认", "并检查", "然后", "并且"} {
		s = strings.TrimSuffix(s, suf)
	}
	s = strings.Trim(s, " ，。,:：;；()（）[]【】\"'`*#-_\u3000")
	if i := strings.IndexAny(s, "(（【["); i > 3 {
		s = strings.TrimSpace(s[:i]) // `demo-repo(Go 1.27` → `demo-repo`
	}
	return strings.TrimSpace(s)
}

// phraseReadable 短语能不能当标题的一半：挡“长半句”（`结论直接作为输出文本返回`）
// 与命令行残渣（`pi update --extensions`）。
func phraseReadable(s string) bool {
	if strings.Contains(s, "--") {
		return false
	}
	r := []rune(s)
	residue := 0
	for _, w := range []string{"了", "把", "被", "作为", "直接", "返回", "输出", "执行", "实现", "完成", "进行", "可以", "需要", "应该", "我们", "你们", "他们", "就是", "还是", "已经", "不能", "不要", "不得", "禁止", "只读", "必须", "只需", "不用", "无需"} {
		if strings.Contains(s, w) {
			residue++
		}
	}
	return !(residue > 0 && len(r) > 6)
}

// phraseNoisy 纯泛词短语：`pi agent`、`extension`、`windows` 当标题等于没写。
//
// 注意 `bash`/`kitty` 这类**项目内的专名**不算泛词 —— 它们正是主题。
func phraseNoisy(s string) bool {
	low := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	for _, bad := range []string{"piagent", "agent", "agents", "extension", "extensions", "windows", "user", "users", "local", "global", "readonly", "只读", "任务", "仓库", "项目"} {
		if low == bad {
			return true
		}
	}
	return false
}

// phraseShapeOK 短语形状闸：长度与字符集（挡住路径、URL、代码片段）。
func phraseShapeOK(s string) bool {
	r := []rune(s)
	cjk := false
	for _, c := range r {
		if c > 127 {
			cjk = true
			break
		}
	}
	minLen := 4
	if cjk {
		minLen = 3 // 中文三字词（`登录页`）也是好短语
	}
	if len(r) < minLen || len(r) > 22 {
		return false
	}
	if strings.ContainsAny(s, "/\\|{}[]<>`$:") || strings.Contains(s, "://") {
		return false
	}
	if strings.Contains(s, "→") || strings.Contains(s, "->") {
		return false // 命令残渣（`→ bash <命令>`）
	}
	if unicode.IsDigit(r[0]) || unicode.IsDigit(r[len(r)-1]) {
		return false // `22-记忆系统开源` 这类路径残渣
	}
	return true
}

// phraseAtBoundary 短语是否**以合法边界**出现在宿主里。
//
// 这一步专治"最长公共子串的碎尸"：`demo-repo` 里截出来的 `gent`、`code`
// 里截出来的 `oding` 都是 LCS 边界落在单词中间的产物，词面看着像词、实际是碎片。
// 规则：短语两端是 ASCII 单词字符时，宿主相邻字符不能也是 ASCII 单词字符。
// 中文没有空格，边界无法判定，所以只按长度兜底。
func phraseAtBoundary(host, phrase string) bool {
	if phrase == "" {
		return false
	}
	idx := 0
	for idx <= len(host)-len(phrase) {
		p := strings.Index(host[idx:], phrase)
		if p < 0 {
			return false
		}
		start := idx + p
		end := start + len(phrase)
		leftOK := start == 0 || !(isASCIIWord(host[start-1]) && isASCIIWord(phrase[0]))
		rightOK := end >= len(host) || !(isASCIIWord(host[end]) && isASCIIWord(phrase[len(phrase)-1]))
		if leftOK && rightOK {
			return true
		}
		idx = start + 1
	}
	return false
}

// longestCommonSubstring 最长公共子串（按 rune，O(n·m)）。
func longestCommonSubstring(a, b string) string {
	ra, rb := []rune(a), []rune(b)
	best, end := 0, 0
	prev := make([]int, len(rb)+1)
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		for j := 1; j <= len(rb); j++ {
			if ra[i-1] != rb[j-1] {
				continue
			}
			cur[j] = prev[j-1] + 1
			if cur[j] > best {
				best, end = cur[j], i
			}
		}
		prev = cur
	}
	return string(ra[end-best : end])
}
