// Package docs 外部文档层：把目录里的文本文件切成段，进 FTS 供召回。
//
// 三条硬约束（见 docs/外部文档层.md）：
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
var defaultExcludes = []string{
	".git", "node_modules", "dist", "build", "vendor", ".venv", "venv",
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
		if exists && oldMTime == mtime && oldSize == int(info.Size()) {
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
func Split(text string, targetBytes, maxChunks int) []store.DocChunk {
	lines := strings.Split(text, "\n")
	var out []store.DocChunk
	var cur []string
	curStart := 1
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
		out = append(out, store.DocChunk{LineFrom: curStart, LineTo: end, Text: body})
	}
	for i, line := range lines {
		lineNo := i + 1
		trimmed := strings.TrimSpace(line)
		// 段边界：标题行、空行（且当前段已经够长）
		isHeading := strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "func ") ||
			strings.HasPrefix(trimmed, "class ") || strings.HasPrefix(trimmed, "def ")
		if len(cur) == 0 {
			curStart = lineNo
		}
		cur = append(cur, line)
		size := 0
		for _, l := range cur {
			size += len(l) + 1
		}
		boundary := (isHeading && len(cur) > 1) || (trimmed == "" && size >= targetBytes/2) || size >= targetBytes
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
	DocID    int64   `json:"doc_id"`
	Rel      string  `json:"rel"`
	Lang     string  `json:"lang"`
	LineFrom int     `json:"line_from"`
	LineTo   int     `json:"line_to"`
	Text     string  `json:"text"`
	Score    float64 `json:"score"`
}

// Find 纯文档检索（不碰会话召回）。
//
// 为什么要有独立入口：把文档段混进会话召回，实测虽能把"哪份文档写过 X"从 0/10 提到 5-6/10，
// 但精确集 hit@1 858→783、notes-20 10/10/10→5/8/8 —— 文档段抢的是会话命中的位置。
// 这是两种查询意图（"我在哪见过这句话" vs "这事当时怎么定的"），不该共用一条排名。
func Find(db *store.DB, query string, limit int) ([]Hit, error) {
	if limit <= 0 {
		limit = 8
	}
	norm := store.Normalize(query)
	qtokens := strings.Fields(store.Bigrams(norm))
	if len(qtokens) == 0 {
		return nil, nil
	}
	var ids []int64
	// 两路候选：整串短语（精确）+ bigram OR（兜底）
	sexpr := store.Bigrams(norm)
	if sexpr != "" {
		rows, err := db.R().Query(`SELECT rowid FROM doc_chunks_fts WHERE doc_chunks_fts MATCH ? ORDER BY rank LIMIT 40`,
			`"`+sexpr+`"`)
		if err == nil {
			for rows.Next() {
				var id int64
				if rows.Scan(&id) == nil {
					ids = append(ids, id)
				}
			}
			rows.Close()
		}
	}
	if len(ids) < 5 {
		var parts []string
		for _, t := range qtokens {
			if len([]rune(t)) >= 2 {
				parts = append(parts, `"`+t+`"`)
			}
		}
		if len(parts) > 0 {
			rows, err := db.R().Query(`SELECT rowid FROM doc_chunks_fts WHERE doc_chunks_fts MATCH ? ORDER BY rank LIMIT 40`,
				strings.Join(parts, " OR "))
			if err == nil {
				for rows.Next() {
					var id int64
					if rows.Scan(&id) == nil {
						ids = append(ids, id)
					}
				}
				rows.Close()
			}
		}
	}
	seen := map[int64]struct{}{}
	var uniq []int64
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
	}
	if len(uniq) > 20 {
		uniq = uniq[:20]
	}
	chunks, docRows, err := db.DocChunksByIDs(uniq)
	if err != nil {
		return nil, err
	}

	// 打分：查询词的覆盖率（cos）+ 路径命中加成。与 recall 的 noteScore 同一口径，
	// 保证"文档检索"和"记忆检索"对同一句话的判断不会互相矛盾。
	qset := map[string]struct{}{}
	for _, t := range qtokens {
		qset[t] = struct{}{}
	}
	var out []Hit
	for _, c := range chunks {
		doc, ok := docRows[c.DocID]
		if !ok {
			continue
		}
		// 用库里存好的 bigram（索引时就算过），别在查询路径上重算 ——
		// 20 段 × 600 字的 Normalize+Bigrams 实测是这条路的真正大头。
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
		score := cos
		// 短语命中：段里出现查询的原文（或其中 ≥8 字的连续片段）时强加分。
		// 这是"我在哪份文档里见过这句话"最直接的正信号，比逐词覆盖率准得多。
		//
		// 代价控制：DP 是 O(查询长度 × 段长度)，全跑会吃掉整条召回的预算
		// （实测 tail 模式 p95 59→118 ms）。所以只在覆盖率够的候选上跑，且段截到 500 字符 ——
		// 超过 500 字符的段落对"这句话在不在里面"没有额外信息。
		if cos < 0.12 {
			continue
		}
		// 短语命中用"8 字滑窗 + strings.Contains"探测，不用最长公共子串 DP。
		// DP 是 O(查询长 × 段长)，自然语言查询上实测把 p50 从 10 拉到 18~29 ms；
		// 而"这句话在不在里面"只需要一个 8 字窗口命中就够，纯子串查找快一个量级。
		if phraseHit(norm, c.Text) {
			score += 0.6
		}
		// 路径命中：只认"够长且像路径片段"的词（`store/pages`），不认 `note` 这种普通词
		lowerRel := strings.ToLower(doc.Rel)
		for t := range qset {
			if len([]rune(t)) >= 5 && strings.Contains(lowerRel, t) {
				score += 0.15
				break
			}
		}
		out = append(out, Hit{
			DocID: doc.ID, Rel: doc.Rel, Lang: doc.Lang,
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
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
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
