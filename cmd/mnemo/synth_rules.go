package main

import (
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/project"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 规则合成问：Doc2Query 的零模型退化版。
//
// 机制同构——把「用户日后可能怎么问」预先写进 session_queries，运行时仍只走 FTS。
// 区别只在生成方式：Doc2Query 靠模型读懂会话再出问句，这里靠模板把会话里的结构化线索
// （标题 / 报错关键词 / 命令 / 项目目录 / 意图动词）翻成问句。
//
// 为什么仍然值得做：开源用户没有可用的模型时，模板问至少能补上「查询侧的提问词」
// （怎么/为什么/报错/怎么清理），这些词在会话正文里往往一次都不出现，而它们正是
// 用户事后提问时一定会用到的词。代价是零——纯离线、纯字符串。
const (
	templateSource  = "template"
	templateModelID = "rules-v1"
	templateMaxQ    = 8 // 每会话最多生成几条（与 Doc2Query 的 6 条同量级，别把索引撑大）
)

// 意图词表：把「会话里出现过什么动作」映射成用户提问时会用的动词。
// 顺序有意义：先匹配到的优先。
var intentRules = []struct {
	kw     []string
	intent string
}{
	{[]string{"卸载", "uninstall"}, "卸载"},
	{[]string{"清理", "删除", "删掉", "rm -", "prune"}, "清理"},
	{[]string{"安装", "install"}, "安装"},
	{[]string{"升级", "更新", "upgrad", "update"}, "升级"},
	{[]string{"迁移", "搬", "move"}, "迁移"},
	{[]string{"清理完", "回收"}, "清理"},
	{[]string{"报错", "error", "error:", "failed", "失败", "exception", "traceback"}, "报错"},
	{[]string{"配置", "config", "settings", "设置"}, "配置"},
	{[]string{"统计", "计数", "统计一下", "count"}, "统计"},
	{[]string{"检查", "复核", "确认", "review", "体检"}, "检查"},
	{[]string{"测试", "test", "pytest"}, "测试"},
	{[]string{"构建", "编译", "build", "compile"}, "构建"},
	{[]string{"慢", "延迟", "性能", "latency", "优化"}, "优化"},
	{[]string{"提交", "commit", "合并", "merge", "分支", "branch"}, "提交"},
	{[]string{"权限", "审批", "approval", "approve"}, "权限"},
	{[]string{"检索", "召回", "搜索", "search", "recall"}, "检索"},
	{[]string{"替换", "改成", "换成"}, "替换"},
	{[]string{"实现", "开发", "新增", "add"}, "实现"},
}

// 标题开头要剥掉的水词/前缀（模型生成的会话标题经常是"继续开发"这类占位句）。
var titlePrefixes = []string{
	"task:", "task：", "继续", "帮我", "请", "麻烦", "现在", "然后", "接着", "再次", "复查", "处理",
}

// 占位标题：这些标题没有内容信息，改用首条用户消息。
var placeholderTitles = []string{
	"继续开发", "继续", "新会话", "会话", "untitled", "no title", "占位", "空会话", "子代理",
}

const (
	// asciiErrRe 从报错文本里抠出「最像标识符/错误类型的那个 token」。
	asciiErrRe = `(?i)(?:error|failed|exception|panic|traceback|cannot|undefined)[:：]?\s*([A-Za-z][A-Za-z0-9_.\-]{3,40})`
	// cmdRe 从 tool_call 文本里抠出命令首段（bash 里 `cmd":"go test ./..."` 这类 JSON 也吃）。
	cmdRe = `(?:"command"\s*:\s*"|^\s*[$>#]\s*|\bcmd:\s*)([^"\\\n]{3,60})`
)

var (
	errExtractRe = regexp.MustCompile(asciiErrRe)
	cmdExtractRe = regexp.MustCompile(cmdRe)
)

// templatesFor 一个会话能生成哪些问句。
type templateInput struct {
	Title   string
	Project string
	First   string   // 首条用户消息
	Errors  []string // 报错片段
	Cmds    []string // 命令片段
}

func synthRulesCmd() *cobra.Command {
	var (
		dbPath     string
		perSession int
		limit      int
		dryRun     bool
	)
	c := &cobra.Command{
		Use:   "rules",
		Short: "规则合成问：用模板把会话结构翻成问句（零模型、无网络）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			res, err := buildTemplateQueries(db, perSession, limit, dryRun, cmd.OutOrStdout())
			if err != nil {
				return err
			}
			if dryRun {
				fmt.Fprintf(cmd.OutOrStdout(), "（--dry-run：打印了 %d 条样例，未写库）\n", res.Shown)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "模板问 %d 条，覆盖 %d/%d 个会话，用时 %s\n",
				res.Added, res.Sessions, res.Total, res.Elapsed.Round(time.Millisecond))
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().IntVar(&perSession, "per-session", templateMaxQ, "每个会话最多生成几条")
	c.Flags().IntVar(&limit, "limit", 100000, "最多处理多少个会话")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "只打印样例不写库")
	return c
}

// templateRun 一次模板问生成的结果（给命令与 index 的自动刷新共用）。
type templateRun struct {
	Added    int
	Sessions int
	Total    int
	Shown    int
	Elapsed  time.Duration
}

// buildTemplateQueries 模板问的实际生成逻辑。
// 抽成函数是因为 index 的 `MNEMO_REFRESH_DERIVED=1` 也要跑它——两处各写一遍迟早分叉。
func buildTemplateQueries(db *store.DB, perSession, limit int, dryRun bool, out io.Writer) (templateRun, error) {
	var res templateRun
	rows, err := db.R().Query(`SELECT id, COALESCE(title,''), COALESCE(project,'') FROM sessions ORDER BY started_at DESC`)
	if err != nil {
		return res, err
	}
	type sess struct{ id, title, project string }
	var ids []sess
	for rows.Next() {
		var s sess
		if err := rows.Scan(&s.id, &s.title, &s.project); err != nil {
			rows.Close()
			return res, err
		}
		ids = append(ids, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}

	tx, err := db.W().Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	if !dryRun {
		// 幂等：整批替换模板问（Doc2Query 行不动，source 区分）
		if _, err := tx.Exec(`DELETE FROM session_queries WHERE source = ?`, templateSource); err != nil {
			return res, err
		}
	}
	stmt, err := tx.Prepare(`INSERT INTO session_queries(session_id, q, q_norm, q_bigram, source, model, created_at)
		VALUES (?1,?2,?3,?4,?5,?6,?7) ON CONFLICT(session_id, q_norm) DO NOTHING`)
	if err != nil {
		return res, err
	}
	defer stmt.Close()

	start := time.Now()
	for i, s := range ids {
		if i >= limit {
			break
		}
		in := templateInput{Title: s.title, Project: s.project}
		in.First = firstUserTurn(db, s.id)
		in.Errors = errorSnippets(db, s.id)
		in.Cmds = commandSnippets(db, s.id)
		qs := templatesFor(in, perSession)
		if len(qs) == 0 {
			continue
		}
		res.Sessions++
		for _, q := range qs {
			norm := store.Normalize(q)
			if norm == "" {
				continue
			}
			if dryRun {
				if res.Shown < 30 {
					fmt.Fprintf(out, "%s\t%s\n", s.id[:8], q)
					res.Shown++
				}
				res.Added++
				continue
			}
			r, err := stmt.Exec(s.id, q, norm, store.Bigrams(norm), templateSource, templateModelID, time.Now().UnixMilli())
			if err != nil {
				return res, err
			}
			if n, _ := r.RowsAffected(); n > 0 {
				res.Added++
			}
		}
	}
	if !dryRun {
		if err := tx.Commit(); err != nil {
			return res, err
		}
	}
	res.Total = len(ids)
	res.Elapsed = time.Since(start)
	return res, nil
}

// templatesFor 把结构化线索翻成问句（去重后按 perSession 截断）。
func templatesFor(in templateInput, perSession int) []string {
	head := headPhrase(in.Title, in.First)
	if head == "" {
		return nil
	}
	if perSession <= 0 {
		perSession = templateMaxQ
	}
	intents := detectIntents(in)

	var cand []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if len([]rune(s)) < 6 || len([]rune(s)) > 80 {
			return
		}
		cand = append(cand, s)
	}

	// 1) 标题 + 通用提问词。这几个模板负责补「怎么/如何/解决」这类查询侧常用词。
	add(head + "怎么解决")
	add(head + "是什么问题")
	// 2) 标题 + 意图动词（意图来自会话里真实出现过的动作）
	for _, it := range intents {
		add(head + "怎么" + it)
	}
	// 3) 报错：用户事后最可能的问法
	for _, e := range in.Errors {
		add(e + " 报错怎么办")
		add("为什么会出现 " + e)
		break // 只要最好的一条，报错类模板最容易撑着索引
	}
	// 4) 命令：把「跑不通」这件事写进索引
	if len(in.Cmds) > 0 {
		add(in.Cmds[0] + " 跑不通怎么办")
		add("怎么运行 " + in.Cmds[0])
	}
	// 5) 项目目录：跨会话的项目维度
	if p := strings.TrimSpace(in.Project); p != "" {
		add(projectName(p) + " 里" + head + "怎么处理")
	}
	// 5.5) 复述类模板族：**2026-12-07 试过一次，判负并回滚**（别再重开）。
	// 试的是五条通用复述问法（"当时是怎么处理的/最后定的是什么/为什么…/配置在哪里/后来改成了什么"），
	// 期望补上查询侧的提问词；实测 base 档：paraphrase-60 5/12/15 → **5/11/14**（@3/@8 都掉；
	// 这是同一次 A/B 会话内的前后对照，别拿去跟 docs/实测与基线.md 里别的时刻的地板相减）、
	// needles 628 → 627、notes-20 8 → 7，只有 xling 不动。根因与 Doc2Query §78 同一条：
	// 模板把"同一件事的多种说法"塞进索引，等于给 FTS 添了一层**稀释**，精确集与笔记集先掉。
	// 重开前提：先把"加问句不稀释"这件事量出来（例如按会话数配额的动态上限），否则只会重演。
	// 6) 英文标识符/路径型的标题补一条英文脚手架（开源用户的语料往往是英文）
	if isMostlyASCII(head) {
		add("how to fix " + head)
		add(head + " not working")
	}

	// 稳定去重（保序）后截断
	seen := map[string]struct{}{}
	out := make([]string, 0, perSession)
	for _, s := range cand {
		key := store.Normalize(s)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, s)
		if len(out) >= perSession {
			break
		}
	}
	return out
}

// headPhrase 取"会话讲的是什么"的短句：优先标题，占位标题退化到首条用户消息。
func headPhrase(title, first string) string {
	t := cleanHead(title)
	if t != "" && !isPlaceholder(t) {
		return t
	}
	return cleanHead(first)
}

func cleanHead(s string) string {
	s = strings.TrimSpace(s)
	low := strings.ToLower(s)
	for _, p := range titlePrefixes {
		if strings.HasPrefix(low, p) {
			s = strings.TrimSpace(s[len(p):])
			low = strings.ToLower(s)
		}
	}
	// 去掉 [auto-sync] 这类方括号前缀与常见分隔符
	if i := strings.LastIndex(s, "]"); i >= 0 && strings.HasPrefix(s, "[") && i < 24 {
		s = strings.TrimSpace(s[i+1:])
	}
	s = strings.Trim(s, "：:，,。.！!？?…-—、 \t\n\"'“”")
	s = strings.Join(strings.Fields(s), " ")
	if i := strings.IndexAny(s, "，。；;?!\n"); i > 3 {
		s = s[:i] // 只取第一句：标题后面的补充说明对"用户会怎么问"没帮助
	}
	s = clipPhrase(s, 32)
	if len([]rune(s)) < 4 {
		return ""
	}
	return s
}

// clipPhrase 截断到 max 个字符，但尽量落在分隔符上——半截词会造出假 bigram。
func clipPhrase(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return strings.TrimSpace(s)
	}
	cut := max
	for i := max; i > max/2; i-- {
		if strings.ContainsRune(" /\\-_、:：", r[i-1]) {
			cut = i - 1
			break
		}
	}
	out := strings.TrimSpace(string(r[:cut]))
	return strings.Trim(out, " /\\-_、:：")
}

func isPlaceholder(s string) bool {
	l := strings.ToLower(s)
	for _, p := range placeholderTitles {
		if l == p || strings.HasPrefix(l, p+"的") {
			return true
		}
	}
	return false
}

// detectIntents 从标题/首条消息/报错/命令里认出 1~3 个意图动词。
func detectIntents(in templateInput) []string {
	hay := strings.ToLower(strings.Join(append([]string{in.Title, in.First}, in.Errors...), " "))
	var out []string
	for _, r := range intentRules {
		for _, kw := range r.kw {
			if strings.Contains(hay, strings.ToLower(kw)) {
				out = append(out, r.intent)
				break
			}
		}
		if len(out) >= 3 {
			break
		}
	}
	return out
}

// errorSnippets 抠出报错里最像"错误类型/标识符"的短片段。
func errorSnippets(db *store.DB, sid string) []string {
	rows, err := db.R().Query(`SELECT CAST(substr(CAST(text AS BLOB),1,1500) AS TEXT) FROM events
		WHERE session_id = ?1 AND (text LIKE '%rror%' OR text LIKE '%失败%' OR text LIKE '%报错%' OR text LIKE '%ailed%')
		ORDER BY turn_idx LIMIT 5`, sid)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	seen := map[string]struct{}{}
	for rows.Next() {
		var text string
		if rows.Scan(&text) != nil {
			continue
		}
		for _, m := range errExtractRe.FindAllStringSubmatch(text, -1) {
			tok := strings.Trim(m[1], "._-/\\")
			if !looksLikeErrorToken(tok) {
				continue
			}
			if _, ok := seen[tok]; ok {
				continue
			}
			seen[tok] = struct{}{}
			out = append(out, tok)
			if len(out) >= 3 {
				return out
			}
		}
	}
	return out
}

// errStopWords SQL/类型名占位词：从报错行里抠出来的"下一个英文词"常常是它们，不是错误本身。
var errStopWords = map[string]struct{}{
	"text": {}, "null": {}, "true": {}, "false": {}, "table": {}, "select": {}, "from": {},
	"where": {}, "insert": {}, "update": {}, "delete": {}, "cast": {}, "substr": {},
	"integer": {}, "blob": {}, "value": {}, "values": {}, "conflict": {}, "pragma": {},
	"rowid": {}, "code": {}, "string": {}, "error": {}, "failed": {}, "cannot": {},
}

// looksLikeErrorToken 只留"像错误类型/标识符"的片段：长度 ≥5，且带下划线/点/数字，
// 或者是驼峰式（Go/Python 的错误类型）。
func looksLikeErrorToken(tok string) bool {
	if len(tok) < 5 {
		return false
	}
	if _, bad := errStopWords[strings.ToLower(tok)]; bad {
		return false
	}
	hasShape := false
	for _, r := range tok {
		if r == '_' || r == '.' || r == '-' || (r >= '0' && r <= '9') {
			hasShape = true
			break
		}
	}
	if hasShape {
		return true
	}
	// 驼峰式：中间有大写字母（MISSING_EXPORT 已被 hasShape 收下，这里收 PermissionDenied）
	for i, r := range tok {
		if i > 0 && r >= 'A' && r <= 'Z' {
			return true
		}
	}
	return len(tok) >= 7
}

// commandSnippets 抠出会话里实际跑过的命令首段。
func commandSnippets(db *store.DB, sid string) []string {
	rows, err := db.R().Query(`SELECT CAST(substr(CAST(text AS BLOB),1,600) AS TEXT) FROM events
		WHERE session_id = ?1 AND kind = 'tool_call' AND tool_name IN ('bash','shell','run_command','exec')
		ORDER BY turn_idx LIMIT 5`, sid)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	seen := map[string]struct{}{}
	for rows.Next() {
		var text string
		if rows.Scan(&text) != nil {
			continue
		}
		for _, m := range cmdExtractRe.FindAllStringSubmatch(text, -1) {
			c := strings.Join(strings.Fields(strings.TrimSpace(m[1])), " ")
			for _, tail := range []string{" &&", " ||", " |", " 2>", " >", " ;"} {
				if i := strings.Index(c, strings.TrimSpace(tail)); i > 0 {
					c = c[:i]
				} else if i := strings.Index(c, tail); i > 0 {
					c = c[:i]
				}
			}
			c = strings.TrimSpace(c)
			// 太短（单个词）或太长（带引号嵌套）的都不像命令
			if len(c) < 4 || len([]rune(c)) > 40 {
				continue
			}
			if _, ok := seen[c]; ok {
				continue
			}
			seen[c] = struct{}{}
			out = append(out, c)
			if len(out) >= 3 {
				return out
			}
		}
	}
	return out
}

func firstUserTurn(db *store.DB, sid string) string {
	var text string
	q := `SELECT CAST(substr(CAST(text AS BLOB),1,300) AS TEXT) FROM events
		WHERE session_id = ?1 AND kind = 'turn' AND role = 'user' ORDER BY turn_idx LIMIT 1`
	if err := db.R().QueryRow(q, sid).Scan(&text); err != nil {
		return ""
	}
	return strings.Join(strings.Fields(text), " ")
}

// projectName 项目短名（node 库、模板问、笔记的 project 字段共用同一个键）。
//
// 实现收在 internal/project：以前同一个概念有三份实现（本文件、retrieve/cluster.go、
// expose/mcp.go），输出不一致 → 笔记/页的项目偏向静默失效。
func projectName(p string) string { return project.Normalize(p) }

func isMostlyASCII(s string) bool {
	ascii, n := 0, 0
	for _, r := range s {
		n++
		if r < 128 {
			ascii++
		}
	}
	return n > 0 && ascii*2 > n
}
