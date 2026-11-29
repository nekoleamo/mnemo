// Package entity 从文本里抽"形态实体"（端口 / 路径 / 包 / 命令 / 环境变量 / 模型名）。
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
)

// Kinds 全部种类（稳定顺序，CLI 与 stats 按它输出）。
var Kinds = []string{KindEnv, KindCmd, KindPkg, KindPath, KindPort, KindModel}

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

	reUUID  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	reDigit = regexp.MustCompile(`[0-9]`)
)

// pathExts 路径必须带的扩展名（不带扩展名的目录串不当路径：那是 pkg/项目名）。
var pathExts = map[string]bool{
	"md": true, "markdown": true, "go": true, "sh": true, "json": true, "jsonl": true,
	"ts": true, "tsx": true, "js": true, "py": true, "ps1": true, "sql": true,
	"yaml": true, "yml": true, "toml": true, "conf": true, "txt": true, "db": true,
}

// Extract 抽出一段文本里的全部实体提及（已按 kind+norm 去重，保留首次出现的字面量）。
func Extract(text string) []Mention {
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
	return out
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
