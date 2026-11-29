package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// note links / note dedupe：笔记之间的边与近似重复（链接化：每条结论不是孤立的）。
//
// 为什么先做成命令而不是偷偷塞进召回：边能不能涨分要用全量评测集量（这是本仓库的纪律）。
// 现在先让"谁跟谁相关"这件事**可见**，`note links <id>` 打开就能看，
// `note dedupe` 把几乎一样的两条列出来给人决定。召回侧要用时再单独加通道。

func noteLinksCmd() *cobra.Command {
	var dbPath string
	var build, asJSON bool
	var top, limit int
	var minWeight float64
	var judge, unjudge bool
	var exportPath, importPath string
	c := &cobra.Command{
		Use:   "links [笔记 id]",
		Short: "笔记之间的边：不带 id 时重建，带 id 时看这条的相关笔记",
		Long: `零模型建边（同项目内 bigram Jaccard + 同 kind 加成，每条取 top N），不调模型、不改正文。

  mnemo note links --build          # 重建全库的边（维护里也会做）
  mnemo note links 12               # 看 12 号笔记的相关笔记
  mnemo note links 12 --json

「结论相反」的边要模型判（两段式，mnemo 自己不发请求）：
  mnemo note links --judge --export /tmp/pairs.jsonl
  → 批处理（每行 {"id","payload"} → 回 {"id","out"}，out 是 {"contradicts":true|false}）
  mnemo note links --judge --import /tmp/pairs.out.jsonl --from /tmp/pairs.jsonl
判"不矛盾"的对会留 kind='compatible' 标记，下一轮不再问；判"相反"的写成 kind='contradicts'。
只在**已有 related 边**里挑对（矛盾几乎总发生在讲同一件事的两条笔记之间）。

判错了 / 结论已经被改写成不矛盾了：mnemo note links --unjudge 45 46
（删掉这一对两个方向的模型判定，回到未判；下次 note links --build 后重判）`,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			if unjudge {
				if len(args) != 2 {
					return fmt.Errorf("--unjudge 需要两个笔记 id：mnemo note links --unjudge 45 46")
				}
				a, err := strconv.ParseInt(args[0], 10, 64)
				if err != nil {
					return fmt.Errorf("笔记 id 要是数字（拿到 %q）", args[0])
				}
				b, err := strconv.ParseInt(args[1], 10, 64)
				if err != nil {
					return fmt.Errorf("笔记 id 要是数字（拿到 %q）", args[1])
				}
				n, err := db.UnjudgeNotePair(a, b)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "已撤销 #%d ↔ #%d 的模型判定 %d 条（mnemo note links --build 后下一轮会重判）\n", a, b, n)
				return nil
			}

			if judge {
				if err := requireTierFor(db, "note-contradict"); err != nil {
					return err
				}
				if importPath != "" {
					_, _, _, err := importNoteContradicts(db, importPath, fromPathOf(cmd), out)
					return err
				}
				if exportPath == "" {
					return fmt.Errorf("两段式：先 `--export /tmp/pairs.jsonl`，批处理跑完再 `--import <结果> --from /tmp/pairs.jsonl`")
				}
				return exportNoteJudgePairs(db, exportPath, limit, out)
			}

			if build || len(args) == 0 {
				edges, notes, err := db.BuildNoteLinks(minWeight, top)
				if err != nil {
					return err
				}
				if asJSON {
					return json.NewEncoder(out).Encode(map[string]int{"edges": edges, "notes": notes})
				}
				fmt.Fprintf(out, "建边 %d 条（参与笔记 %d 条，阈值 %.2f，每条最多 %d 条边）\n", edges, notes, minWeight, top)
				if len(args) == 0 {
					return nil
				}
			}

			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("笔记 id 要是数字（拿到 %q）", args[0])
			}
			links, err := db.ListNoteLinks(id, limit)
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(out).Encode(links)
			}
			if len(links) == 0 {
				fmt.Fprintf(out, "笔记 %d 没有边（内容与其它笔记重合度都低于阈值）\n", id)
				return nil
			}
			for _, l := range links {
				n, err := db.NoteByID(l.Dst)
				text := ""
				if err == nil && n != nil {
					text = firstLine(n.Text, 60)
				}
				// declared 要看得见：这是人（或写结论时的模型）说过的，不是算出来的
				mark := ""
				if l.Origin == "declared" {
					mark = "[声明] "
				}
				if l.Stale {
					mark = "[失效] " + mark
				}
				fmt.Fprintf(out, "  → #%d  %.2f  %-10s %s%s\n", l.Dst, l.Weight, l.Kind, mark, text)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&build, "build", false, "重建全库的边")
	c.Flags().IntVar(&top, "top", 5, "每条笔记最多留几条边")
	c.Flags().IntVar(&limit, "limit", 20, "查看时最多列几条")
	c.Flags().Float64Var(&minWeight, "min-weight", 0.12, "建边的最低重合度")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	c.Flags().BoolVar(&judge, "judge", false, "判「结论相反」的边（两段式：--export / --import）")
	c.Flags().BoolVar(&unjudge, "unjudge", false, "撤销一对笔记的模型判定：--unjudge <a> <b>")
	c.Flags().StringVar(&exportPath, "export", "", "（--judge）导出待判的笔记对到 JSONL")
	c.Flags().StringVar(&importPath, "import", "", "（--judge）回写模型判定的结果")
	c.Flags().String("from", "", "（--judge --import）导出文件；批处理输出是 {\"i\":序号} 时按它映射")
	return c
}

// noteJudgePrompt 「结论相反」的判定提示词。
//
// 为什么结论要这么窄：模型很容易把"不同侧面 / 一条更具体 / 场景不同"判成矛盾，
// 而这类误判的代价是"两条都被标成相反" —— 注入时人看见会以为是库出错。
const noteJudgePrompt = `你在给一个本地记忆库的两条笔记打标签：它们的结论是否**互相矛盾**。

A：%s
B：%s

只输出一行 JSON：{"contradicts":true|false}

判 true 的条件（必须同时满足）：
1. 两条讲的是**同一件事**（同一个对象 + 同一个维度）；
2. 结论**方向相反**：一条说"要/用 A"，另一条说"不要/不要用 A"，或一个说"成立"另一个说"不成立"。

判 false 的情况（这些都不是矛盾）：
- 互补（一条讲做法、一条讲原因或前提）；
- 一条更具体（"用 pnpm" vs "用 pnpm，但 CI 用 npm"）；
- 场景/项目/时间不同；
- 只是措辞不同、意思一样。`

// exportNoteJudgePairs 导出待判的笔记对（只导还没判过的近邻对）。
func exportNoteJudgePairs(db *store.DB, path string, limit int, out io.Writer) error {
	pairs, err := db.NoteJudgePairs(limit)
	if err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	enc := json.NewEncoder(bw)
	for _, p := range pairs {
		if err := enc.Encode(map[string]any{
			"id":      notePairID(p.Src, p.Dst),
			"payload": fmt.Sprintf(noteJudgePrompt, oneLineText(p.A, 300), oneLineText(p.B, 300)),
		}); err != nil {
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if len(pairs) == 0 {
		fmt.Fprintln(out, "没有待判的笔记对（先 mnemo note links --build 建边；判过的不会再问）")
		return nil
	}
	fmt.Fprintf(out, "已导出 %d 对待判笔记 → %s\n", len(pairs), path)
	fmt.Fprintf(out, "下一步：批处理后 mnemo note links --judge --import <结果> --from %s\n", path)
	return nil
}

// notePairID 导出主键：src-dst（批处理可能只回 {"i":序号}，所以还要能用 --from 映射）。
func notePairID(src, dst int64) string { return fmt.Sprintf("%d-%d", src, dst) }

// importNoteContradicts 回写判定结果。返回 (相反, 不矛盾, 丢弃)。
func importNoteContradicts(db *store.DB, path, fromPath string, out io.Writer) (int, int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, 0, err
	}
	defer f.Close()
	ids, err := readNotePairIDs(fromPath)
	if err != nil {
		return 0, 0, 0, err
	}
	allowed, err := db.NoteJudgePairs(100000) // 只认"这一轮真的导出过、且还没判过"的对
	if err != nil {
		return 0, 0, 0, err
	}
	ok := make(map[string]bool, len(allowed))
	for _, p := range allowed {
		ok[notePairID(p.Src, p.Dst)] = true
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	var contra, compat, dropped int
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			ID  string `json:"id"`
			I   *int   `json:"i"`
			Out string `json:"out"`
			OK  *bool  `json:"ok"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			dropped++
			continue
		}
		if row.OK != nil && !*row.OK {
			dropped++
			continue
		}
		id := row.ID
		if id == "" && row.I != nil && *row.I >= 0 && *row.I < len(ids) {
			id = ids[*row.I]
		}
		src, dst, okID := parseNotePairID(id)
		if !okID {
			dropped++
			continue
		}
		// 出处校验：只认"这一轮真的该判、且还没判过"的对 —— 模型凭空写个 id 不能往库里塞边
		if !ok[notePairID(src, dst)] {
			dropped++
			continue
		}
		verdict, hasWhy := parseContradictOut(row.Out)
		if !hasWhy {
			dropped++
			continue
		}
		if verdict {
			if err := db.SetNoteContradicts(src, dst, 0.9); err != nil {
				return contra, compat, dropped, err
			}
			contra++
			continue
		}
		if err := db.MarkNoteCompatible(src, dst); err != nil {
			return contra, compat, dropped, err
		}
		compat++
	}
	if err := sc.Err(); err != nil {
		return contra, compat, dropped, err
	}
	fmt.Fprintf(out, "相反 %d 对 · 不矛盾 %d 对 · 丢弃 %d 条\n", contra, compat, dropped)
	fmt.Fprintf(out, "看结果：mnemo note links <id>（kind=contradicts 的就是判过相反的）\n")
	return contra, compat, dropped, nil
}

// parseNotePairID "12-34" → (12, 34)。
func parseNotePairID(s string) (int64, int64, bool) {
	a, b, found := strings.Cut(strings.TrimSpace(s), "-")
	if !found {
		return 0, 0, false
	}
	src, err := strconv.ParseInt(a, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	dst, err := strconv.ParseInt(b, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return src, dst, true
}

// readNotePairIDs 读导出文件里的 pair id 顺序（批处理回 {"i":序号} 时按它映射）。
func readNotePairIDs(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			ID string `json:"id"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			return nil, fmt.Errorf("导出文件坏行：%s", tailText(line, 80))
		}
		out = append(out, row.ID)
	}
	return out, sc.Err()
}

// parseContradictOut 解析判定输出：允许 ```json 围栏与多余空白。
func parseContradictOut(s string) (bool, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	s = strings.TrimSpace(s)
	if s == "" {
		return false, false
	}
	var wrap struct {
		Contradicts *bool `json:"contradicts"`
	}
	if err := json.Unmarshal([]byte(s), &wrap); err == nil && wrap.Contradicts != nil {
		return *wrap.Contradicts, true
	}
	// 模型有时只吐 true/false
	switch strings.ToLower(s) {
	case "true", "yes", "是":
		return true, true
	case "false", "no", "否":
		return false, true
	}
	return false, false
}

// note dedupe：把"几乎同一句话"的笔记列出来；--apply 才把它们标成 superseded（可回退）。
//
// 为什么不自动合并：「看起来一样」的两条结论经常差一个前提条件（"用 pnpm" vs "用 pnpm 但 CI 用 npm"）。
// 所以默认只报告；--apply 只做**状态迁移**（不删、不改正文），回退是 `mnemo note state <id> accepted`。
func noteDedupeCmd() *cobra.Command {
	var dbPath string
	var asJSON, apply bool
	var threshold float64
	c := &cobra.Command{
		Use:   "dedupe",
		Short: "近似重复的笔记：默认只报告，--apply 标成 superseded（可回退）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			// 边可能还没建过：先建一遍再查（幂等，零模型）
			if _, _, err := db.BuildNoteLinks(0, 0); err != nil {
				return err
			}
			pairs, err := db.DuplicateNotes(threshold)
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(out).Encode(pairs)
			}
			if len(pairs) == 0 {
				fmt.Fprintf(out, "没有重合度 ≥ %.2f 的笔记对\n", threshold)
				return nil
			}
			applied := 0
			for _, p := range pairs {
				a, errA := db.NoteByID(p.Src)
				b, errB := db.NoteByID(p.Dst)
				if errA != nil || errB != nil || a == nil || b == nil {
					continue
				}
				// 留"更早的"那条（先写下来的通常是原始结论），把后一条标 superseded 指回它
				keep, drop := a, b
				if b.CreatedAt < a.CreatedAt {
					keep, drop = b, a
				}
				fmt.Fprintf(out, "  %.2f  #%d 与 #%d\n    留：#%d %s\n    重：#%d %s\n",
					p.Weight, a.ID, b.ID, keep.ID, firstLine(keep.Text, 60), drop.ID, firstLine(drop.Text, 60))
				if apply && drop.State != "superseded" {
					sid := keep.ID
					if _, err := db.UpdateNote(drop.ID, store.NotePatch{State: "superseded", SupersededBy: &sid}); err != nil {
						return err
					}
					applied++
				}
			}
			if apply {
				fmt.Fprintf(out, "\n已标记 %d 条为 superseded（回退：mnemo note state <id> accepted）\n", applied)
			} else {
				fmt.Fprintln(out, "\n只报告，没改库。确认后加 --apply（只改状态，不删正文；可回退）")
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().Float64Var(&threshold, "threshold", 0.85, "重合度阈值（0~1）")
	c.Flags().BoolVar(&apply, "apply", false, "真的改状态（默认只报告）")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	return c
}

// note state：手改一条笔记的状态（`note dedupe --apply` 的回退入口）。
func noteStateCmd() *cobra.Command {
	var dbPath string
	var quiet bool
	c := &cobra.Command{
		Use:   "state <id> <accepted|rejected|pending|superseded>",
		Short: "改一条笔记的状态（dedupe 回退、误判恢复都靠它）",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("id 要是数字（拿到 %q）", args[0])
			}
			state := strings.TrimSpace(args[1])
			ok := false
			for _, s := range store.NoteStates {
				if s == state {
					ok = true
				}
			}
			if !ok {
				return fmt.Errorf("状态只能是 %s（拿到 %q）", strings.Join(store.NoteStates, " / "), state)
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			patch := store.NotePatch{State: state}
			if state != "superseded" {
				zero := int64(0)
				patch.SupersededBy = &zero // 顺手清掉"被谁取代"的指针，否则状态与指针会自相矛盾
			}
			changed, err := db.UpdateNote(id, patch)
			if err != nil {
				return err
			}
			if !changed {
				return fmt.Errorf("没有 id=%d 的笔记", id)
			}
			if !quiet {
				fmt.Fprintf(cmd.OutOrStdout(), "笔记 %d → %s\n", id, state)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&quiet, "quiet", false, "不打印确认行")
	return c
}

// 导出：把结论层写成 markdown（"库里的东西要能在文件系统里看见"）。
//
// 为什么值得做：mnemo 的结论一直只存在 SQLite 里 —— 不能 git、不能 diff、不能拿编辑器看。
// 导出是**只读**动作（不写库），落地目录用户自己决定（放仓库里就跟着仓库走）。
var slugUnsafe = regexp.MustCompile(`[^\p{L}\p{N}\-_]+`)

func exportCmd() *cobra.Command {
	var dbPath, dir, project string
	var notesOnly, pagesOnly, factsOnly bool
	c := &cobra.Command{
		Use:   "export",
		Short: "把结论层导出成 markdown（笔记/页/事实，带 frontmatter，可 git 可 diff）",
		Long: `只读导出，不改库。默认三样都导；--notes / --pages / --facts 只要其中一样。

  mnemo export --md ./memory            # → ./memory/notes/*.md pages/*.md facts/*.md
  mnemo export --md ./memory --project pi

为什么不做成"以 markdown 为唯一真相"：检索性能靠 SQLite 的 FTS/trigram/bigram 三套索引，
把真相搬到文件系统就得重建这些能力。markdown 是**出口**，不是存储。
`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if dir == "" {
				return fmt.Errorf("要给个目录：mnemo export --md <目录>")
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			all := !notesOnly && !pagesOnly && !factsOnly
			n, err := exportMarkdown(db, dir, project, all || notesOnly, all || pagesOnly, all || factsOnly)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已导出 %d 个文件 → %s\n", n, dir)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&dir, "md", "", "导出目录（必填）")
	c.Flags().StringVar(&project, "project", "", "只导这个项目（空 = 全部）")
	c.Flags().BoolVar(&notesOnly, "notes", false, "只导笔记")
	c.Flags().BoolVar(&pagesOnly, "pages", false, "只导页")
	c.Flags().BoolVar(&factsOnly, "facts", false, "只导事实")
	return c
}

// exportMarkdown 把三样结论写进 <dir>/{notes,pages,facts}，返回写出的文件数。
//
// 文件名的可移植性：slug 只留字母/数字/中划线下划线（中文保留），并加 id 前缀防重名。
func exportMarkdown(db *store.DB, dir, project string, wantNotes, wantPages, wantFacts bool) (int, error) {
	written := 0
	write := func(sub, name, body string) error {
		p := filepath.Join(dir, sub)
		if err := os.MkdirAll(p, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(p, name), []byte(body), 0o644); err != nil {
			return err
		}
		written++
		return nil
	}
	stamp := time.Now().Format("2006-01-02")

	if wantNotes {
		notes, err := db.ListNotes(project, "", "", 10000)
		if err != nil {
			return written, err
		}
		for _, n := range notes {
			if n.State == "rejected" {
				continue
			}
			links, _ := db.ListNoteLinks(n.ID, 10)
			var sb strings.Builder
			fmt.Fprintf(&sb, "---\nid: %d\nkind: %s\nproject: %s\nscope: %s\nstate: %s\ncreated: %s\nimportance: %.2f\n",
				n.ID, n.Kind, n.Project, n.Scope, n.State, time.UnixMilli(n.CreatedAt).Format(time.RFC3339), n.Importance)
			if len(links) > 0 {
				sb.WriteString("links:\n")
				for _, l := range links {
					fmt.Fprintf(&sb, "  - id: %d\n    kind: %s\n    weight: %.2f\n", l.Dst, l.Kind, l.Weight)
				}
			}
			sb.WriteString("---\n\n")
			sb.WriteString(n.Text)
			sb.WriteString("\n")
			if len(links) > 0 {
				sb.WriteString("\n## 相关笔记\n\n")
				for _, l := range links {
					fmt.Fprintf(&sb, "- [[note-%d]]（%.2f，%s）\n", l.Dst, l.Weight, l.Kind)
				}
			}
			if err := write("notes", fmt.Sprintf("note-%d-%s.md", n.ID, slug(n.Text)), sb.String()); err != nil {
				return written, err
			}
		}
	}

	if wantPages {
		pages, err := db.ListPages(project, 10000)
		if err != nil {
			return written, err
		}
		for _, p := range pages {
			var sb strings.Builder
			fmt.Fprintf(&sb, "---\nid: %d\nproject: %s\nslug: %s\nrevision: %d\nsource: %s\nupdated: %s\nstale: %t\nexported: %s\n---\n\n# %s\n\n%s\n",
				p.ID, p.Project, p.Slug, p.Revision, p.Source, time.UnixMilli(p.UpdatedAt).Format(time.RFC3339), p.Stale, stamp,
				p.Question, p.ContentMD)
			if err := write("pages", fmt.Sprintf("page-%d-%s.md", p.ID, slug(p.Question)), sb.String()); err != nil {
				return written, err
			}
		}
	}

	if wantFacts {
		facts, err := db.ListFacts(project, "all", 10000)
		if err != nil {
			return written, err
		}
		byProject := map[string][]store.Fact{}
		for _, f := range facts {
			byProject[f.Project] = append(byProject[f.Project], f)
		}
		keys := make([]string, 0, len(byProject))
		for k := range byProject {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, proj := range keys {
			var sb strings.Builder
			fmt.Fprintf(&sb, "---\nproject: %s\nexported: %s\ncount: %d\n---\n\n", proj, stamp, len(byProject[proj]))
			for _, f := range byProject[proj] {
				fmt.Fprintf(&sb, "- **%s**：%s", f.SubjectRaw, f.Claim)
				if f.InvalidAt > 0 {
					fmt.Fprintf(&sb, "（%s ~ %s，已失效）",
						time.UnixMilli(f.ValidAt).Format("2006-01-02"), time.UnixMilli(f.InvalidAt).Format("2006-01-02"))
				} else if f.ValidAt > 0 {
					fmt.Fprintf(&sb, "（自 %s 起有效）", time.UnixMilli(f.ValidAt).Format("2006-01-02"))
				}
				sb.WriteString("\n")
			}
			if err := write("facts", "facts-"+slug(proj)+".md", sb.String()); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

// slug 把一句话压成可移植的文件名片段（中文保留，空白与标点折成单个 -）。
func slug(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "untitled"
	}
	s = slugUnsafe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if r := []rune(s); len(r) > 40 {
		s = string(r[:40])
	}
	if s == "" {
		return "untitled"
	}
	return s
}
