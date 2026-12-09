// Package docs 外部文档层：把目录里的文本文件切成段，进 FTS 供召回。
//
// 三条硬约束（见 docs/设计取舍.md §5.1）：
//  1. **默认关**：召回权重默认 0，注入不读 doc 层 —— 没开就一分钱不花、一个字节不进提示；
//  2. **零模型**：FTS + bigram + 路径/标题加权，base 档可用；
//  3. **可删**：两张表 + 一个命令，删掉不影响会话记忆。
//
// 切段规则刻意简单：按标题/空行切，单段 400~1200 字节。
// 不上 AST —— 那要按语言各写一套解析，收益只在"函数级切片"，先用 docs-20 评测集说话。
package docs

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/domain"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 默认排除目录：这些是"语料爆炸"的来源（一个 node_modules 能顶一万个文件）。
//
// `.pi` 是工作流草稿（任务卡 / 审查账本），不是给人查的文档：它会逐字复制
// 评测集里的 phrase，导致 doc-30 的题被自己的任务卡抢答（实测 165 文件 /
// 883 段，30 条里 17 条 phrase 已被复制）。注意 `doc rm <子目录>` 是 no-op、
// `doc index --exclude` 不持久（maintain 重索引时不带 Excludes），排除只能落在
// 这张表里。
//
// `.backups` 同理：它是仓内归档（旧版 CHANGELOG 全文、退役方案的拷贝），带真实读数与题面片段。
// 2026-12-09 实测：把 1043 行的旧 CHANGELOG 归档进去后，下一次 `doc index .` 就把它收进了
// 文档层 —— 与“仓内不建 docs/archive”是同一条理由，只是换了个目录名。
//
// `site` 是官网：它必然**逐段复述**文档里的话（落地页的作用就是这个），进文档层就等于给每个
// 题面多备一份同义答案。2026-12-09 实测：收进去后 doc-30 从 11/19/26 · 0.52 掉到 10/17/26 · 0.49
// （跨语言 @1 2→1、精确串 @3 4→3）。官网给人看，不给人查。
var defaultExcludes = []string{
	".git", ".pi", ".backups", "site", "node_modules", "dist", "build", "vendor", ".venv", "venv",
	"__pycache__", ".next", ".cache", "target", "bin", "obj", "Pods",
}

// 默认收录的扩展名（只索引"读得懂的文本"）。
var defaultExts = map[string]bool{
	".md": true, ".markdown": true, ".txt": true, ".rst": true,
	".go": true, ".py": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true,
	".json": true, ".yaml": true, ".yml": true, ".toml": true, ".ini": true, ".conf": true,
	".sh": true, ".ps1": true, ".sql": true, ".proto": true, ".css": true, ".html": true,
	".java": true, ".rs": true, ".c": true, ".h": true, ".cc": true, ".cpp": true,
}

// Opt 索引参数。
type Opt struct {
	Root       string
	Includes   []string // 额外收录的扩展名（".vue" 之类）
	Excludes   []string // 额外排除的目录名
	MaxFileKB  int      // 单文件上限（默认 1024 KB）
	MaxChunks  int      // 单文件最多几段（默认 400）
	ChunkBytes int      // 单段目标字节（默认 800）
	Dry        bool
	// Force 无视 mtime+size 全部重切。
	//
	// 为什么需要：切段规则/派生列（A1 的 heading、text_rel）属于**索引器**，不体现在文件 mtime 上 ——
	// 改完规则如果不强制重切，存量段会一直带着空列，看起来"功能没生效"。
	Force bool
}

// Result 一次索引的结果（四个数字是"增量真的生效"的证据）。
type Result struct {
	Added       int
	Updated     int
	Skipped     int // mtime+size 没变
	Deleted     int // 文件已不存在
	Chunks      int
	Bytes       int64
	ElapsedMS   int64
	SkippedDirs []string
}

// Index 索引一棵目录树（增量：mtime+size 没变就跳过）。
func Index(db *store.DB, opt Opt) (Result, error) {
	var res Result
	if opt.Root == "" {
		return res, os.ErrInvalid
	}
	root, err := filepath.Abs(opt.Root)
	if err != nil {
		return res, err
	}
	if opt.MaxFileKB <= 0 {
		opt.MaxFileKB = 1024
	}
	if opt.MaxChunks <= 0 {
		opt.MaxChunks = 400
	}
	if opt.ChunkBytes <= 0 {
		opt.ChunkBytes = 800
	}
	exts := map[string]bool{}
	for k := range defaultExts {
		exts[k] = true
	}
	// 域包追加的扩展名（docs.extensions）—— **追加**而不是替换：
	// 换域时"少索引了 .md/.go"不会报错，只会让文档层静默变空（§5.3 的继承式追加语义）。
	if p, err := domain.Load(domain.Resolve("", metaDomain(db))); err == nil {
		for _, e := range p.Docs.Extensions {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			exts[strings.ToLower(e)] = true
		}
	}
	for _, e := range opt.Includes {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		exts[strings.ToLower(e)] = true
	}
	excludes := map[string]bool{}
	for _, d := range defaultExcludes {
		excludes[d] = true
	}
	for _, d := range opt.Excludes {
		if d = strings.TrimSpace(d); d != "" {
			excludes[d] = true
		}
	}

	// 先收集磁盘上的文件（相对路径），用于后面判"哪些已删除"
	onDisk := map[string]struct{}{}
	var files []string
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 权限问题跳过，不让一棵坏文件废掉整次索引
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && excludes[name] {
				res.SkippedDirs = append(res.SkippedDirs, path)
				return fs.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		if !exts[ext] {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.Size() > int64(opt.MaxFileKB)<<10 {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		onDisk[rel] = struct{}{}
		files = append(files, rel)
		return nil
	})
	if walkErr != nil {
		return res, walkErr
	}
	sort.Strings(files)

	for _, rel := range files {
		full := filepath.Join(root, rel)
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		mtime := info.ModTime().UnixMilli()
		_, oldMTime, oldSize, exists, err := db.DocFileState(root, rel)
		if err != nil {
			return res, err
		}
		if exists && !opt.Force && oldMTime == mtime && oldSize == int(info.Size()) {
			res.Skipped++
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		if isBinary(data) {
			continue
		}
		chunks := Split(string(data), opt.ChunkBytes, opt.MaxChunks)
		if opt.Dry {
			if exists {
				res.Updated++
			} else {
				res.Added++
			}
			res.Chunks += len(chunks)
			continue
		}
		if _, err := db.ReplaceDoc(store.Doc{
			Root: root, Rel: rel, Lang: strings.TrimPrefix(strings.ToLower(filepath.Ext(rel)), "."),
			Bytes: int(info.Size()), MTime: mtime,
		}, chunks); err != nil {
			return res, err
		}
		if exists {
			res.Updated++
		} else {
			res.Added++
		}
		res.Chunks += len(chunks)
		res.Bytes += info.Size()
	}

	// 清理：库里属于这棵树、但磁盘上已经没有的文件
	if !opt.Dry {
		indexed, err := db.ListDocs(root, 1_000_000)
		if err != nil {
			return res, err
		}
		for _, doc := range indexed {
			if _, ok := onDisk[doc.Rel]; ok {
				continue
			}
			gone, err := db.DeleteDoc(root, doc.Rel)
			if err != nil {
				return res, err
			}
			if gone {
				res.Deleted++
			}
		}
	}
	return res, nil
}

// Split 把一个文件切成段：按**标题/空行**切，再按目标字节数合并小段、拆分大段。
//
// 行号是 1-based，且 line_to 是这一段的最后一行 —— 这决定了召回结果里
// "internal/store/pages.go:120-168" 这样的引用能不能让人直接跳过去。
//
// A1（2026-11-29）：每段带一条**标题链面包屑**（`Heading`）。
// 为什么需要它：目录页抢答（`docs/README.md` 一堆链接）与"哪一节讲过 X"都靠它 ——
// 段自己的正文里往往没有标题词，只有归属才能把"这一节在讲构建"告诉打分器。
func Split(text string, targetBytes, maxChunks int) []store.DocChunk {
	lines := strings.Split(text, "\n")
	var out []store.DocChunk
	var cur []string
	curStart := 1
	// 标题栈：层级 → 标题文字。保留最近 3 级（再长的面包屑对检索无益，只是噪声）。
	type hd struct {
		level int
		title string
	}
	var stack []hd
	breadcrumb := func() string {
		from := 0
		if len(stack) > 3 {
			from = len(stack) - 3
		}
		parts := make([]string, 0, len(stack)-from)
		for _, h := range stack[from:] {
			parts = append(parts, h.title)
		}
		return strings.Join(parts, " › ")
	}
	curHeading := ""
	flush := func(end int) {
		if len(cur) == 0 {
			return
		}
		body := strings.TrimSpace(strings.Join(cur, "\n"))
		cur = nil
		if body == "" {
			return
		}
		if len(out) >= maxChunks {
			return
		}
		out = append(out, store.DocChunk{LineFrom: curStart, LineTo: end, Text: body, Heading: curHeading})
	}
	for i, line := range lines {
		lineNo := i + 1
		trimmed := strings.TrimSpace(line)
		// 段边界：标题行、空行（且当前段已经够长）
		isHeading := strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "func ") ||
			strings.HasPrefix(trimmed, "class ") || strings.HasPrefix(trimmed, "def ")
		if isHeading {
			// 标题行是**下一段的头部**，不是上一段的尾部：先在上一个标题行之前收口。
			// （旧行为是把标题行当上一段的最后一行 —— 于是"§2.3 打分口径"这种标题
			//   会算进上一节的正文里，面包屑也跟着错位。）
			if len(cur) > 1 {
				flush(lineNo - 1)
			}
			// 标题层级：markdown 数 `#`；代码（func/class/def）当二级，至少比文件级低一层。
			level := strings.Count(trimmed, "#")
			if level == 0 || !strings.HasPrefix(trimmed, "#") {
				level = 2
			}
			title := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			// 去掉行尾的 `#`（`## 标题 ##` 也是合法 markdown）
			title = strings.TrimSpace(strings.TrimRight(title, "#"))
			for len(stack) > 0 && stack[len(stack)-1].level >= level {
				stack = stack[:len(stack)-1]
			}
			stack = append(stack, hd{level: level, title: title})
			curHeading = breadcrumb()
		}
		if len(cur) == 0 {
			curStart = lineNo
		}
		cur = append(cur, line)
		size := 0
		for _, l := range cur {
			size += len(l) + 1
		}
		// 标题行不再当 boundary（它已经收口过了）；剩下的只有空行与字节上限。
		boundary := (trimmed == "" && size >= targetBytes/2) || size >= targetBytes
		if boundary {
			flush(lineNo)
			curStart = lineNo + 1
		}
	}
	flush(len(lines))
	return out
}

// isBinary 二进制嗅探（前 512 字节里有 NUL 就当二进制：图片/压缩包/数据库）。
func isBinary(data []byte) bool {
	n := len(data)
	if n > 512 {
		n = 512
	}
	for i := 0; i < n; i++ {
		if data[i] == 0 {
			return true
		}
	}
	return false
}

// Hit 一次文档检索的命中。
type Hit struct {
	ChunkID  int64   `json:"-"` // doc_chunks.id：融合排序与向量路的关节，不进对外 JSON（A2 起才需要它）
	DocID    int64   `json:"doc_id"`
	Rel      string  `json:"rel"`
	Lang     string  `json:"lang"`
	LineFrom int     `json:"line_from"`
	LineTo   int     `json:"line_to"`
	Text     string  `json:"text"`
	Score    float64 `json:"score"`
}

// A1（2026-11-29）的打分口径：**bm25 + 文件角色降权 + 字段权重**。
//
// 为什么换掉自算 cos（§1.3 实测）：cos 的分母随段长变小，短代码行天然占优 —— 8 条人工问里
// top1 只有 2/8；换成 FTS5 的 bm25（自带长度归一化）后 3/8。更重要的是 cos 闸 0.12 把答案
// 挡在候补之外（候选覆盖 4/8 → 7/8），所以闸门降到 0.05，且**只当"候选入闸"，不参与排序**。
const (
	// docCosGate 候选入闸的余弦下限（只决定"进不进候选"）。
	docCosGate = 0.05
	// bm25 字段权重：heading > text > rel，text_bigram 是正文的 CJK 重复索引（给半权避免双计）。
	docWHeading = 2.0
	docWText    = 1.0
	docWRel     = 0.8
	docWBigram  = 0.5
	// docPhraseBonus 原文命中的倍率（段里出现查询的 ≥8 字连续片段）。
	// 用乘法而不是加法：bm25 的分数量级随语料变化，加法在那个尺度上没有意义。
	docPhraseBonus = 1.6
)

// Find 纯文档检索（不碰会话召回）。
//
// 为什么要有独立入口：把文档段混进会话召回，实测虽能把"哪份文档写过 X"从 0/10 提到 5-6/10，
// 但精确集 hit@1 858→783、notes-20 10/10/10→5/8/8 —— 文档段抢的是会话命中的位置。
// 这是两种查询意图（"我在哪见过这句话" vs "这事当时怎么定的"），不该共用一条排名。
func Find(db *store.DB, query string, limit int) ([]Hit, error) {
	return findWithGate(db, query, limit, docCosGate)
}

// findWithGate 同 Find，但候选闸可指定。
//
// 为什么要把闸门做成参数：A1 的判据之一是"0.05 的候选集必须**包含** 0.12 的"
// （TestDocCosGateLowIsSuperset）—— 降闸只许放宽、不许换人，这条只能靠两次同参调用来证明。
func findWithGate(db *store.DB, query string, limit int, cosGate float64) ([]Hit, error) {
	if limit <= 0 {
		limit = 8
	}
	out, err := ftsRanked(db, query, cosGate)
	if err != nil {
		return nil, err
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ftsRanked 纯 FTS 路的完整候选（排序好的前 20 条，**不按 limit 截断**）。
//
// 为什么单独拆出来（A2）：向量融合要的是"每条的排名"而不是"前 N 条"，
// 而 w=0 时必须逐字节回到改造前的输出 —— 两条路共用同一个排序函数，就不存在
// "关闭向量后走的是另一份代码"这种偏差（TestDocFindRRFWeightZeroByteIdentical 钉住）。
func ftsRanked(db *store.DB, query string, cosGate float64) ([]Hit, error) {
	norm := store.Normalize(query)
	qtokens := strings.Fields(store.Bigrams(norm))
	if len(qtokens) == 0 {
		return nil, nil
	}
	order, bm := docCandidates(db, norm, qtokens)
	if len(order) == 0 {
		return nil, nil
	}
	if len(order) > 20 {
		order = order[:20]
	}
	chunks, docRows, err := db.DocChunksByIDs(order)
	if err != nil {
		return nil, err
	}
	qset := map[string]struct{}{}
	for _, t := range qtokens {
		qset[t] = struct{}{}
	}
	var out []Hit
	for _, id := range order {
		c, ok := chunks[id]
		if !ok {
			continue
		}
		doc, ok := docRows[c.DocID]
		if !ok {
			continue
		}
		// 候选入闸用余弦（廉价、只看"词覆盖了多少"）。用库里存好的 bigram，
		// 别在查询路径上重算 —— 20 段 × 600 字的 Normalize+Bigrams 曾是这条路的大头。
		bigram := c.Bigram
		if bigram == "" {
			bigram = store.Bigrams(store.Normalize(c.Text))
		}
		have := map[string]struct{}{}
		for _, t := range strings.Fields(bigram) {
			have[t] = struct{}{}
		}
		hit := 0
		for t := range qset {
			if _, ok := have[t]; ok {
				hit++
			}
		}
		if hit == 0 {
			continue
		}
		cos := float64(hit) / mathSqrt(float64(len(qset))*float64(len(have)))
		if cos < cosGate {
			continue
		}
		// 排序用 bm25（FTS5 返回负数，越小越好 → 取反变"越大越好"），再乘角色与原文命中。
		score := -bm[id]
		score *= roleWeight(doc.Rel, c.Text)
		if phraseHit(norm, c.Text) {
			score *= docPhraseBonus
		}
		out = append(out, Hit{
			ChunkID: id, DocID: doc.ID, Rel: doc.Rel, Lang: doc.Lang,
			LineFrom: c.LineFrom, LineTo: c.LineTo, Text: c.Text, Score: score,
		})
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].Score != out[b].Score {
			return out[a].Score > out[b].Score
		}
		if out[a].Rel != out[b].Rel {
			return out[a].Rel < out[b].Rel
		}
		return out[a].LineFrom < out[b].LineFrom
	})
	return out, nil
}

// docCandidates 两路取候选并按 bm25 去重排序：整串短语（精确）+ bigram OR（兜底）。
//
// 返回值 order 是"最好的在前"的 rowid 列表，bm 是每个 rowid 的 bm25 原值（负数）。
func docCandidates(db *store.DB, norm string, qtokens []string) (order []int64, bm map[int64]float64) {
	bm = map[int64]float64{}
	seen := map[int64]struct{}{}
	add := func(q string) {
		rows, err := db.R().Query(`SELECT rowid, bm25(doc_chunks_fts, ?2, ?3, ?4, ?5)
			FROM doc_chunks_fts WHERE doc_chunks_fts MATCH ?1
			ORDER BY bm25(doc_chunks_fts, ?2, ?3, ?4, ?5) LIMIT 40`,
			q, docWHeading, docWText, docWRel, docWBigram)
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var s float64
			if rows.Scan(&id, &s) != nil {
				continue
			}
			if _, dup := seen[id]; dup {
				if s < bm[id] {
					bm[id] = s // 两路都命中：取更好的那个
				}
				continue
			}
			seen[id] = struct{}{}
			bm[id] = s
			order = append(order, id)
		}
	}
	// 整串短语：中文 bigram 串拼成一个短语查询，命中"这句话原样出现"的段。
	if sexpr := store.Bigrams(norm); sexpr != "" {
		add(`"` + sexpr + `"`)
	}
	// 兜底：bigram OR（短语没命中时仍要能按词命中）
	if len(order) < 5 {
		var parts []string
		for _, t := range qtokens {
			if len([]rune(t)) >= 2 {
				parts = append(parts, `"`+t+`"`)
			}
		}
		if len(parts) > 0 {
			add(strings.Join(parts, " OR "))
		}
	}
	return order, bm
}

// roleWeight 按"文件角色"降权（A1 第 2 项）。
//
// 依据（§1.3 实测）：换 bm25 后 2/3 的错答首条落在测试/夹具文件，1/3 落在目录页
// （只有一堆链接的那一页）。两类文件的共同点是"词多但不回答问题"。
//
// 为什么不做扩展名先验：实测只值 top1 +1/8，且与角色降权同向重叠（方案 §0.2 决策一）。
func roleWeight(rel, text string) float64 {
	switch {
	case isTestOrFixture(rel):
		return 0.6
	case isLinkDirectory(text):
		return 0.85
	default:
		return 1.0
	}
}

// isTestOrFixture 测试与夹具文件（`*_test.go` / `testdata/` / `*.bak`）。
func isTestOrFixture(rel string) bool {
	if strings.HasSuffix(rel, "_test.go") || strings.HasSuffix(rel, ".bak") {
		return true
	}
	return strings.Contains(rel, "/testdata/") || strings.HasPrefix(rel, "testdata/")
}

// isLinkDirectory 这一段是不是"一堆链接"（目录页）。
//
// 为什么按链接密度而不是按文件名（"README.md ×0.85"）：项目根 README 是正经首页
// （有正文，而且常常就是答案本身）—— 按文件名降权会把真答案一起压掉。
// 目录页的特征是**过半的行都是链接**，这个判据在段的粒度上也成立，不需要额外存一列。
func isLinkDirectory(text string) bool {
	lines, links := 0, 0
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		lines++
		if strings.Contains(l, "](") {
			links++
		}
	}
	return lines >= 3 && links*2 >= lines
}

// phraseHit 查询里有没有 ≥8 字的连续片段原样出现在文档段里。
//
// 比最长公共子串 DP 快得多（DP 是 O(n×m)，这里是 K 次子串查找，K ≤ 10）。
// 覆盖不到"跨标点的近似重复"，但那本来就是噪声而不是正信号。
func phraseHit(norm, text string) bool {
	q := []rune(store.Normalize(norm))
	t := strings.ToLower(text)
	if len(q) < 8 {
		return false
	}
	windows := 0
	for start := 0; start+8 <= len(q) && windows < 10; start += 4 {
		win := string(q[start : start+8])
		if strings.Contains(t, strings.ToLower(win)) {
			return true
		}
		windows++
	}
	return false
}

func mathSqrt(f float64) float64 {
	if f <= 0 {
		return 1
	}
	// 牛顿迭代两轮足够（输入是整数比值，精度要求到 1e-3）
	x := f
	for i := 0; i < 24; i++ {
		x = (x + f/x) / 2
	}
	return x
}

// metaDomain 库里选的域包（meta.domain；空 = 默认包）。
func metaDomain(db *store.DB) string {
	if db == nil {
		return ""
	}
	v, _ := db.MetaGet("domain")
	return v
}
