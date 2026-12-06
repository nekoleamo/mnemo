// Package entity 从文本里抽"形态实体"（端口 / 路径 / 包 / 命令 / 环境变量 / 模型名 /
// 版本号 / 配置键 / 组件名）。
//
// 定位（方案 §3.3）：**零模型的形态索引**，不是知识图谱。抽取器只认"长得就像实体"的串，
// 不做类型推断、不做消歧 —— 那两件事都要模型，而需求侧目前 0 条证据（168 条注入查询里
// 端口 0、配置键 0）。
//
// v1 的规则全部来自**在真库上跑过一遍 v0 之后**的误报清单（6706 个单位）：
//
//	kind    v0 的误报                       v1 收紧
//	port    2026/2006（年份）、00000 这类全零   只认 host:port、:port、端口 N；排除 19xx/20xx 与全零
//	path    //127.0.0.1、./...              必须带扩展名白名单，或以 ~/ 开头
//	pkg     aaaa-bbbb-cccc-dddddddddddd     模块路径须含 /；或 ≥2 连字符且非 UUID、非同字符重复
//	cmd     只抓到命令名（8 个 distinct）     命令名 + 1~3 段子命令（mnemo doc roots add）
//
// 一个刻意的取舍：**宁可漏，不要错**。`n_mentions=1` 默认不展示（v1 实测一次性比例 25%~67%），
// 误报靠"N 次提及"过滤而不是靠规则硬猜。
//
// v2（2026-11-29，B2 的前置）：加了三类 —— `version`（版本号）、`config`（配置键/常量，不是环境变量）、
// `component`（组件/项目名，**词表来自本库自己长出来的 project 名**，不硬编码）。
// 依据是 B2 判定门的两条硬数据：991 条 active 事实里只有 60 条含 ≥2 个实体，
// 而"能连边的断言"总量决定了关系层密度的天花板。v2 之后同一口径 45 → **130** 条（实测脚本在 §111.8）。
// 同一轮把 path 的扩展名白名单扩到 css/html/xml/mod/sum/plist/mjs 等 —— 语料里
// "site/style.css"、"go.mod/go.sum" 这类文件此前一条都抽不到。
package entity

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// 实体种类（闭集；与 entities.kind 一一对应）。
const (
	KindEnv   = "env"   // 环境变量：MNEMO_HOME
	KindCmd   = "cmd"   // 命令 + 子命令：mnemo doc roots add
	KindPkg   = "pkg"   // 包/模块：github.com/nekoleamo/mnemo/internal/store
	KindPath  = "path"  // 文件路径：docs/bench-tuning.md、~/.mnemo/mnemo.db
	KindPort  = "port"  // 端口：18201
	KindModel = "model" // 模型：Qwen3-Embedding-0.6B
	// v2 的三类（见包注释：B2 判定门逼出来的）
	KindVersion   = "version"   // 版本号：v0.8.7 / 0.9.1→0.10.0（这类是 replaced_by 的主力）
	KindConfig    = "config"    // 配置键/常量：EXCLUDED_DIRS、TEI_HTTP_TIMEOUT（不是环境变量本身）
	KindComponent = "component" // 组件/项目名：来自本库的 project 词表（webapp / contextdb / agent-harness）
)

// Kinds 全部种类（稳定顺序，CLI 与 stats 按它输出）。
var Kinds = []string{KindEnv, KindCmd, KindPkg, KindPath, KindPort, KindModel,
	KindVersion, KindConfig, KindComponent}

// Mention 一处提及。
type Mention struct {
	Kind    string
	Key     string // 字面量（给人看）
	Norm    string // 去重键
	Snippet string // 命中处前后 60 字
}

// Norm 去重键：小写 + 去掉 `-`/`_`。
//
// 同一套纪律在 project 归一化里也用过：**只影响去重，不改字面量**。
// 于是 `foo-proj` 与 `fooproj` 归一个实体，但展示时用它第一次出现的形态。
func Norm(key string) string {
	s := strings.ToLower(strings.TrimSpace(key))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	return s
}

// 各 kind 的形态正则。刻意不用 \b 包住整串（CJK 邻接时 \b 行为反直觉），改用显式边界。
var (
	reEnv = regexp.MustCompile(`[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+`)

	// port：三种合法上下文，别的数字一律不当端口。
	// :port —— 冒号前只能是**空白或开头**。
	//
	// 这条规则被误报逼着收紧了两次：`note:12`（引用串）先逼掉了"字母开头"，
	// 然后 Go 的切片表达式 `order[:20]` / `s[:200]` 又把 `[:` 带了进来 ——
	// 所以现在只认"上下文中真的是个地址"的写法（`listen :8080`、` :9000 上起服务`）。
	// 代价：`"addr":":8080"`（前面是引号）抽不到，按"宁可漏不要错"接受。
	rePortColon = regexp.MustCompile(`(?:^|\s):([0-9]{2,5})\b`)
	// host:port —— host 只认 `localhost`、带点的域名/点分 IP。
	//
	// 这两条限制都是**实测误报**逼出来的：
	//   · `[\w.-]+:port` 会把 `12:30`（时间）当 host=12；
	//   · 只要"带字母的单词"就把 `note:12` / `page:1` / `fact:34`（引用串）当成了端口 12/1/34。
	// 代价是 `myhost:8080` 这种裸主机名抽不到 —— 按"宁可漏不要错"取舍（见包注释）。
	rePortHost = regexp.MustCompile(`(?:localhost|(?:\d{1,3}\.){3}\d{1,3}|[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)+):([0-9]{2,5})\b`)
	rePortCN   = regexp.MustCompile(`端口(?:是|为|号)?\s*([0-9]{2,5})`)

	// path：至少两段、含 `/`；是否"带扩展名白名单"由 pathOK 判。
	//
	// 允许相对路径（`docs/bench-tuning.md`）—— 语料里大半是相对路径，
	// 而"没有扩展名的目录串"（`internal/store`）由 pathOK 挡掉，不会混成路径。
	rePath = regexp.MustCompile(`[A-Za-z0-9~._@+\\-]*(?:/[A-Za-z0-9._@+\\-]+)+`)

	// pkg：带域名的模块路径（github.com/x/y），或 ≥2 连字符的包名（go-redis-cache）。
	rePkgModule = regexp.MustCompile(`[a-z0-9][a-z0-9.-]*\.[a-z]{2,}/[A-Za-z0-9._/-]+`)
	rePkgHyphen = regexp.MustCompile(`[a-z][a-z0-9]*(?:-[a-z0-9]+){2,}`)

	// cmd：命令名必须在白名单里（v0 只看"像单词"，抓到的全是普通词）。
	reCmd = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(mnemo|git|go|npm|pnpm|yarn|docker|docker-compose|uv|pip|python3|node|cargo|brew|sqlite3|curl|gh|tar|make|just)\s+([a-z][a-z0-9-]*)((?:\s+[a-z][a-z0-9-]*){0,2})`)

	// model：已知模型家族 + 至少一个数字（`GLM` 单独出现不算模型）。
	reModel = regexp.MustCompile(`(?:[Qq]wen|GLM|glm|GPT|gpt|Claude|claude|Gemini|gemini|Llama|llama|Mistral|mistral|DeepSeek|deepseek|Phi|phi)[A-Za-z0-9._-]*`)

	// version：`v` 前缀允许两段（v1.6），否则必须三段（0.9.1）。
	//
	// 为什么这么严：放成"任意 x.y"会把尺寸（`3.2G`）、坐标（`1004.5`）全抓进来 ——
	// 实测第一版 177 条命中里一半是这类噪声。RE2 没有 lookahead，所以"前后不能是点/字母"
	// 这条边界在 versionOK 里按**下标**判（`127.0.0` 这种 IP 前缀就是靠它挡掉的）。
	reVersion = regexp.MustCompile(`\b(?:v\d+\.\d+(?:\.\d+)?|\d+\.\d+\.\d+)\b`)

	// config：SNAKE_CASE 的键/常量（≥2 段，全大写）。环境变量本身归 env（见 Extract 里的排除）。
	reConfig = regexp.MustCompile(`\b[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\b`)

	reUUID  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	reDigit = regexp.MustCompile(`[0-9]`)
)

// pathExts 路径必须带的扩展名（不带扩展名的目录串不当路径：那是 pkg/项目名）。
var pathExts = map[string]bool{
	"md": true, "markdown": true, "go": true, "sh": true, "json": true, "jsonl": true,
	"ts": true, "tsx": true, "js": true, "py": true, "ps1": true, "sql": true,
	"yaml": true, "yml": true, "toml": true, "conf": true, "txt": true, "db": true,
	// v2：语料里大量出现但这些此前一条都抽不到（`site/style.css`、`go.mod/go.sum`、
	// `latest.plist`、`*.mjs`）。它们正是"组件之间怎么连"的落点。
	"css": true, "html": true, "htm": true, "xml": true, "mod": true, "sum": true,
	"plist": true, "mjs": true, "cjs": true, "jsx": true, "vue": true, "rs": true,
	"rb": true, "php": true, "proto": true, "bak": true, "log": true, "ini": true,
	"cfg": true, "gradle": true, "properties": true, "gitignore": true,
}

// Extract 抽出一段文本里的全部实体提及（不带组件词表；老调用点与用例用这个）。
func Extract(text string) []Mention { return ExtractWith(text, nil) }

// ExtractWith 同 Extract，但带**组件词表**（本库自己长出来的 project 名）。
//
// 为什么词表要外部给：`component` 不是形态实体（没有 `host:port` 那种强模式），
// 唯一可靠的判据是"它是不是我们自己项目/组件的名字"。词表由 store 从
// sessions/facts/notes/cards 的 project 列里取（排除 `*`/`tmp`/`local` 这类通用值），
// 所以换一台机器、换一批项目，行为自然跟着变，没有硬编码。
func ExtractWith(text string, vocab []string) []Mention {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var out []Mention
	seen := map[string]bool{}
	add := func(kind, key string) {
		key = strings.TrimSpace(key)
		if key == "" {
			return
		}
		k := kind + "\x00" + Norm(key)
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, Mention{Kind: kind, Key: key, Norm: Norm(key), Snippet: snippet(text, key)})
	}

	for _, m := range reEnv.FindAllString(text, -1) {
		if len(m) >= 4 {
			add(KindEnv, m)
		}
	}
	for _, m := range rePortColon.FindAllStringSubmatch(text, -1) {
		if v, ok := portOK(m[1]); ok {
			add(KindPort, v)
		}
	}
	for _, m := range rePortHost.FindAllStringSubmatch(text, -1) {
		if v, ok := portOK(m[1]); ok {
			add(KindPort, v)
		}
	}
	for _, m := range rePortCN.FindAllStringSubmatch(text, -1) {
		if v, ok := portOK(m[1]); ok {
			add(KindPort, v)
		}
	}
	for _, m := range rePath.FindAllString(text, -1) {
		if pathOK(m) {
			add(KindPath, m)
		}
	}
	for _, m := range rePkgModule.FindAllString(text, -1) {
		add(KindPkg, strings.TrimRight(m, "/"))
	}
	for _, m := range rePkgHyphen.FindAllString(text, -1) {
		// 模型名不是包名：`gpt-4o-mini` 会被"≥2 连字符"规则误当包（实测出现过），
		// 而它同时命中模型正则 —— 这种交集一律归 model。
		if reModel.MatchString(m) && reDigit.MatchString(m) {
			continue
		}
		if pkgOK(m) {
			add(KindPkg, m)
		}
	}
	for _, m := range reCmd.FindAllStringSubmatch(text, -1) {
		add(KindCmd, strings.Join(strings.Fields(m[1]+" "+m[2]+m[3]), " "))
	}
	for _, m := range reModel.FindAllString(text, -1) {
		if reDigit.MatchString(m) && len(m) >= 4 {
			add(KindModel, m)
		}
	}
	// ---- v2 三类 ----
	for _, loc := range reVersion.FindAllStringIndex(text, -1) {
		if v, ok := versionOK(text, loc[0], loc[1]); ok {
			add(KindVersion, v)
		}
	}
	for _, m := range reConfig.FindAllString(text, -1) {
		// 环境变量归 env（有值的、要 export 的那类）；剩下的 SNAKE_CASE 是代码常量/配置键。
		// 两者都算"键"，但分开的用处不同：env 回答"这个环境变量是什么"，
		// config 回答"这个文件里那个开关叫什么"—— B2 的错法之一正是把它们混成一边。
		if isEnvLike(m) {
			add(KindEnv, m)
			continue
		}
		add(KindConfig, m)
	}
	if len(vocab) > 0 {
		for _, w := range vocab {
			if len(w) < 3 {
				continue
			}
			if containsToken(text, w) {
				add(KindComponent, w)
			}
		}
	}
	return out
}

// versionOK 版本号候选的边界检查（`127.0.0.1` 的 "127.0.0" 不是版本）。
//
// 判据：紧邻的点/字母/斜杠都说明这是更长串的一部分 —— IP、路径段（`v1.2/internal`）、
// 模型名（`GLM-4.7-Flash` 里的 `4.7` 本来就过不了"必须三段或带 v"那道门）。
func versionOK(text string, i, j int) (string, bool) {
	if i > 0 {
		switch text[i-1] {
		case '.', '/', '-':
			return "", false
		}
	}
	if j < len(text) {
		switch text[j] {
		case '.', '/', '-':
			return "", false
		}
	}
	return text[i:j], true
}

// isEnvLike 这个 SNAKE_CASE 串是不是环境变量（而不是代码常量）。
//
// 判据刻意保守：只有"已知的凭据/配置前缀"或"带 _KEY/_TOKEN/_URL/_HOME 这类语义后缀"
// 才算 env。剩下的（EXCLUDED_DIRS、FIRST_PARTY_SECTION_ORDER）是文件里的常量 ——
// 上一轮 B2 把它们当 env 用，是 24 条边里 2 条错的直接原因。
func isEnvLike(s string) bool {
	for _, p := range []string{"MNEMO_", "PI_", "ACME_", "VISION_", "COHERE_", "OPENAI_",
		"ANTHROPIC_", "DEEPSEEK_", "AZURE_", "OLLAMA_", "GEMINI_", "QWEN_", "PATH", "HOME"} {
		if strings.HasPrefix(s, p) || s == p {
			return true
		}
	}
	for _, suf := range []string{"_KEY", "_TOKEN", "_URL", "_HOME", "_HOST", "_PORT", "_ENDPOINT",
		"_SECRET", "_PASSWORD", "_TIMEOUT", "_PROXY"} {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
}

// containsToken 词 w 是否作为**独立 token** 出现在文本里（大小写不敏感）。
//
// 不用正则：词表里可能有 `C++` 这种字符，且这条路径会被 594 张卡 × 词表长度调用，
// 正则编译/匹配反而更慢。边界判据是"前后不是字母数字或 _-/"（与 conpmonent 词形态一致）。
func containsToken(text, w string) bool {
	lt, lw := strings.ToLower(text), strings.ToLower(w)
	from := 0
	for {
		i := strings.Index(lt[from:], lw)
		if i < 0 {
			return false
		}
		i += from
		before := byte(' ')
		if i > 0 {
			before = lt[i-1]
		}
		after := byte(' ')
		if j := i + len(lw); j < len(lt) {
			after = lt[j]
		}
		if !isWordByte(before) && !isWordByte(after) {
			return true
		}
		from = i + 1
	}
}

// 边界判据里**包含 `.`**：`notes.go`、`fooproj.pub` 里的词是文件名的一部分，
// 不是"提到了这个组件"。实测不加这一条时，词表里的 `notes` 一条就贡献 265 次误配。
func isWordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
		b == '_' || b == '-' || b == '/' || b == '.'
}

// portOK 数字串是不是端口：范围 1..65535，排除年份（19xx/20xx）与全零。
//
// 为什么把年份单独拎出来：`2026` 在笔记里出现频率极高（日期、版本号），
// 而 v0 的"4~5 位数字"规则把它全抓了（实测 2026/2006 是最多的误报）。
func portOK(s string) (string, bool) {
	if len(s) < 2 || len(s) > 5 {
		return "", false
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return "", false
		}
		n = n*10 + int(r-'0')
	}
	if n == 0 || n > 65535 {
		return "", false
	}
	if n >= 1900 && n <= 2099 {
		return "", false // 年份
	}
	// 全零（0000/00000）已经被 n==0 挡住；这里再挡一下 "00012" 这种前导零写法
	if strings.HasPrefix(s, "0") {
		return "", false
	}
	return s, true
}

// pathOK 路径必须带白名单扩展名，或以 `~/` 开头；同时排除 `//host`、`./...` 这类形态。
func pathOK(p string) bool {
	if strings.Contains(p, "...") || strings.HasPrefix(p, "//") {
		return false
	}
	if strings.HasPrefix(p, "~") {
		return true
	}
	// 取最后一段的扩展名
	base := p
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		base = p[i+1:]
	}
	dot := strings.LastIndexByte(base, '.')
	if dot < 0 || dot == len(base)-1 {
		return false
	}
	return pathExts[strings.ToLower(base[dot+1:])]
}

// pkgOK 连字符形态的包名：UUID 与"同字符重复"都不算。
//
// 为什么要这两条排除：v0 把测试夹具的 `aaaa-bbbb-cccc-dddddddddddd` 当成了包名，
// 而那种串既不是模块也不是包 —— 它只是占位符。
func pkgOK(s string) bool {
	if reUUID.MatchString(strings.ToLower(s)) {
		return false
	}
	segs := strings.Split(s, "-")
	// "同字符重复"段（aaaa / bbbb / cccc）是占位符的特征，不是包名 —— v0 的 UUID 误报就是这种串
	for _, seg := range segs {
		if len(seg) >= 3 && strings.Count(seg, seg[:1]) == len(seg) {
			return false
		}
	}
	long := 0
	for _, seg := range segs {
		if len(seg) >= 3 {
			long++
		}
	}
	if long < 2 {
		return false // 只有一段像样的词，是连字符词而不是包
	}
	return true
}

// snippet 命中处前后 60 字（按 rune，中文不会被腰斩）。
func snippet(text, key string) string {
	i := strings.Index(text, key)
	if i < 0 {
		i = strings.Index(strings.ToLower(text), strings.ToLower(key))
	}
	if i < 0 {
		return ""
	}
	const half = 60
	start := i
	for back := 0; start > 0 && back < half; back++ {
		_, size := utf8.DecodeLastRuneInString(text[:start])
		start -= size
	}
	end := i + len(key)
	for fwd := 0; end < len(text) && fwd < half; fwd++ {
		_, size := utf8.DecodeRuneInString(text[end:])
		end += size
	}
	out := text[start:end]
	if start > 0 {
		out = "…" + out
	}
	if end < len(text) {
		out += "…"
	}
	return out
}
