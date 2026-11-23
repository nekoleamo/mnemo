package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// synthItem 一条待合成问的会话画像（离线喂给免费通道）。
type synthItem struct {
	SessionID string `json:"session_id"`
	Payload   string `json:"payload"`
}

// synthOut 免费通道产出的一条结果。
type synthOut struct {
	I     int    `json:"i"`
	OK    bool   `json:"ok"`
	Out   string `json:"out"`
	Model string `json:"model"`
}

// enKeywordPrompt 给**索引侧**用的提示词（要关键词，不是完整问句）。
//
// 与评测侧的提问式提示词刻意不同：两边用同一句提示词生成，英文复述题的"命中"就变成
// "同源的同一句话"，数字会假。改这句提示词等于换了一条通道，跑 bench eval 才算数。
//
// **只要 2 条**（§65.3 的实测）：这条通道的权重是 2.4，一个会话给的说法越多，
// "别人的说法"越容易把不相干会话顶上来。同一批 190 个会话、同一份模型产出：
// 每会话 6 条 → en-80 base 34/46/55→**26/39/53**、en-holdout 25/35/43→**13/25/38**；
// 每会话 2 条 → en-80 **34/47/55**、en-holdout **26/36/44**（与只覆盖 118 个会话的原状持平）。
// 也就是说：覆盖率可以扩（118→298 会话），但**每个会话只留 2 条**。
const enKeywordPrompt = `Write 2 SHORT English search phrases a user would type later to find this session.
2~5 words each, one per line, no numbering, no quotes.
`

// enKeywordsPerSession 每个会话最多贡献几条英文关键词（import 侧硬上限，模型的产出再多也截）。
const enKeywordsPerSession = 2

func synthCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "synth",
		Short: "合成问：离线为会话生成「用户会怎么问」（doc2query 走模型 / rules 走模板 / en 走英文关键词）",
	}
	c.AddCommand(synthExportCmd(), synthImportCmd(), synthStatsCmd(), synthRulesCmd())
	return c
}

// synthExportCmd 导出会话画像，交给免费通道批量生成。
func synthExportCmd() *cobra.Command {
	var dbPath, outPath, lang, promptOut string
	var perSession int
	c := &cobra.Command{
		Use:   "export",
		Short: "导出会话画像（→ 批处理入口用；--lang en 导英文关键词的候选）",
		Long: `导出会话画像，交给你配的批处理入口批量生成，再 synth import 入仓。

--lang zh（默认）：给中文查询预先写"用户会怎么问"，写进 source=doc2query（w=0.8）。
--lang en：给英文会话预先写英文关键词，写进 source=doc2query-en（w=2.4，只服务英文查询）。
以前这条路靠 scripts/gen-en-set.py 兼职（"造评测集"的脚本在造索引）：新会话永远拿不到
英文关键词，base 档英文复述只能靠字面匹配。现在候选条件在 store 里只有一份（
EnSynthCandidates），doctor 报的缺口与导出条数必须对得上。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if lang != "zh" && lang != "en" {
				return fmt.Errorf("--lang 只接 zh / en，得到 %q", lang)
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			// 候选条件在 store 里只有一份（`synthCandidateWhere` / `enSynthCandidateWhere`）：doctor
			// 报的"待补 N"与这里真正导出的条数必须对得上，否则又是一个"文档说有、实际没有"。
			// 关键一条：只挡当前通道的 source —— 被 rules 模板问或另一语言通道覆盖过不等于
			// 有人会怎么问，以前按"有任何合成问"过滤，导致只有模板问的会话**永远排不进**队列（实测 84 个）。
			var cands []store.SynthCandidate
			if lang == "en" {
				cands, err = db.EnSynthCandidates(perSession)
			} else {
				cands, err = db.Doc2QueryCandidates(perSession)
			}
			if err != nil {
				return err
			}
			var items []synthItem
			for _, c := range cands {
				payload := buildProfile(db, c.ID, c.Title, c.Project)
				if lang == "en" {
					payload = buildProfileEn(db, c.ID, c.Title, c.Project)
				}
				items = append(items, synthItem{SessionID: c.ID, Payload: payload})
			}

			f, err := os.Create(outPath)
			if err != nil {
				return err
			}
			defer f.Close()
			w := bufio.NewWriter(f)
			enc := json.NewEncoder(w)
			for _, it := range items {
				if err := enc.Encode(it); err != nil {
					return err
				}
			}
			if err := w.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "导出 %d 个会话画像 → %s\n", len(items), outPath)
			if len(items) == 0 {
				if lang == "en" {
					fmt.Fprintln(cmd.OutOrStdout(), "没有待补的英文会话：英文会话都已有 doc2query-en 关键词（看覆盖：mnemo synth stats）")
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "没有待补会话：所有符合条件的会话都已有 doc2query 合成问（看覆盖：mnemo synth stats）")
				}
				return nil
			}
			if lang == "en" {
				if err := os.WriteFile(promptOut, []byte(enKeywordPrompt), 0o644); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "关键词式提示词 → %s（索引侧不用提问式提示词，否则和评测集同源）\n", promptOut)
				if backlog, err := db.EnSynthBacklog(); err == nil && backlog > len(items) {
					fmt.Fprintf(cmd.OutOrStdout(), "待补队列还有 %d 个英文会话（这次只导了 %d，去掉 --limit 可全导）\n", backlog-len(items), len(items))
				}
				outsPath := strings.Replace(outPath, ".jsonl", "-out.jsonl", 1)
				fmt.Fprintln(cmd.OutOrStdout(), "下一步：")
				fmt.Fprintf(cmd.OutOrStdout(),
					"  your-batch --in %s --field payload --prompt-file %s --out %s --model your-provider/model --concurrency 8\n", outPath, promptOut, outsPath)
				fmt.Fprintln(cmd.OutOrStdout(), "  （--model 别省：免费档默认那条会无视英文提示词写回中文，import 会把它们当非英文丢掉）")
				fmt.Fprintf(cmd.OutOrStdout(),
					"  mnemo synth import --in %s --outs %s --model en-kw-prompt --source doc2query-en\n", outPath, outsPath)
				return nil
			}
			if backlog, err := db.Doc2QueryBacklog(); err == nil && backlog > len(items) {
				fmt.Fprintf(cmd.OutOrStdout(), "待补队列还有 %d 个会话（这次只导了 %d，去掉 --limit 可全导）\n", backlog-len(items), len(items))
			}
			fmt.Fprintln(cmd.OutOrStdout(), "下一步：")
			fmt.Fprintf(cmd.OutOrStdout(),
				"  your-batch --in %s --field payload --prompt-file /tmp/synth-prompt.txt --out /tmp/synth-out.jsonl --concurrency 8\n", outPath)
			fmt.Fprintln(cmd.OutOrStdout(), "  mnemo synth import --in /tmp/synth-out.jsonl")
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&outPath, "out", "/tmp/synth-in.jsonl", "输出文件")
	c.Flags().StringVar(&lang, "lang", "zh", "zh = 中文提问（doc2query）/ en = 英文关键词（doc2query-en）")
	c.Flags().StringVar(&promptOut, "prompt-out", "/tmp/synth-en-prompt.txt", "--lang en 时写出的关键词式提示词文件")
	c.Flags().IntVar(&perSession, "limit", 100000, "最多导出多少个会话")
	return c
}

// buildProfile 组装喂给模型的会话画像：标题 + 项目 + 改过的文件 + 首尾结论。
func buildProfile(db *store.DB, sid, title, project string) string {
	return buildProfileLang(db, sid, title, project, false)
}

// buildProfileEn 英文版画像（英文字段名）：让模型不把关键词写成中文。
//
// 为何不能直接用中文画像（§63.4）：英文会话 + 中文字段名，免费档模型有相当比例的
// 产出会掉回中文（Spark 4B 实测 26 行里 9 行中文），而中文关键词进 doc2query-en
// 就是纯噪声（这道通道只对英文查询开）。
func buildProfileEn(db *store.DB, sid, title, project string) string {
	return buildProfileLang(db, sid, title, project, true)
}

func buildProfileLang(db *store.DB, sid, title, project string, en bool) string {
	var b strings.Builder
	if en {
		fmt.Fprintf(&b, "Title: %s\n", trimRunes(title, 120))
		if project != "" {
			fmt.Fprintf(&b, "Project: %s\n", filepath.Base(project))
		}
	} else {
		fmt.Fprintf(&b, "标题：%s\n", trimRunes(title, 120))
		if project != "" {
			fmt.Fprintf(&b, "项目：%s\n", filepath.Base(project))
		}
	}
	rows, err := db.R().Query(`SELECT DISTINCT COALESCE(path,'') FROM events
		WHERE session_id = ?1 AND path IS NOT NULL AND path <> '' LIMIT 6`, sid)
	if err == nil {
		var paths []string
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil && p != "" {
				paths = append(paths, filepath.Base(p))
			}
		}
		rows.Close()
		if len(paths) > 0 {
			if en {
				fmt.Fprintf(&b, "Files: %s\n", strings.Join(paths, ", "))
			} else {
				fmt.Fprintf(&b, "涉及文件：%s\n", strings.Join(paths, "、"))
			}
		}
	}
	// 首尾各一段 assistant 文本（结论往往在尾部）
	for _, q := range []string{
		`SELECT CAST(substr(CAST(text AS BLOB),1,220) AS TEXT) FROM events WHERE session_id=?1 AND role='assistant' AND kind='turn' ORDER BY turn_idx LIMIT 1`,
		`SELECT CAST(substr(CAST(text AS BLOB),1,260) AS TEXT) FROM events WHERE session_id=?1 AND role='assistant' AND kind='turn' ORDER BY turn_idx DESC LIMIT 1`,
	} {
		var txt string
		if err := db.R().QueryRow(q, sid).Scan(&txt); err == nil && txt != "" {
			if en {
				fmt.Fprintf(&b, "Excerpt: %s\n", strings.Join(strings.Fields(txt), " "))
			} else {
				fmt.Fprintf(&b, "片段：%s\n", strings.Join(strings.Fields(txt), " "))
			}
		}
	}
	return b.String()
}

// synthImportCmd 把模型产出写进 session_queries（含 bigram 与 FTS 触发器）。
func synthImportCmd() *cobra.Command {
	var dbPath, inPath, outPath, model, source string
	c := &cobra.Command{
		Use:   "import",
		Short: "导入合成问到库（幂等，按 session_id + 归一化去重）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 导出顺序与批处理产出的 i 一一对应，需要同一份 export 文件来还原 session_id
			ins, err := readSynthItems(inPath)
			if err != nil {
				return err
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			f, err := os.Open(inPath)
			_ = f
			if err != nil {
				return err
			}
			defer f.Close()

			if outPath == "" {
				outPath = strings.Replace(inPath, "-in.jsonl", "-out.jsonl", 1)
			}
			outs, err := readSynthOuts(outPath)
			if err != nil {
				return fmt.Errorf("读 %s: %w（先跑批处理入口）", outPath, err)
			}

			tx, err := db.W().Begin()
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if source == "" {
				source = "doc2query"
			}
			stmt, err := tx.Prepare(`INSERT INTO session_queries(session_id, q, q_norm, q_bigram, source, model, created_at)
				VALUES (?1,?2,?3,?4,?5,?6,?7)
				ON CONFLICT(session_id, q_norm) DO NOTHING`)
			if err != nil {
				return err
			}
			defer stmt.Close()

			added, dup, nonEn, overCap := 0, 0, 0, 0
			// 每会话上限：见 enKeywordsPerSession 的注释（铺满整库会让 base 档英文召回腰斩）
			have := map[string]int{}
			countEn := func(sid string) int {
				if n, ok := have[sid]; ok {
					return n
				}
				var n int
				_ = tx.QueryRow(`SELECT COUNT(*) FROM session_queries WHERE session_id=?1 AND source='doc2query-en'`, sid).Scan(&n)
				have[sid] = n
				return n
			}
			for _, o := range outs {
				if !o.OK || strings.TrimSpace(o.Out) == "" {
					continue
				}
				if o.I < 0 || o.I >= len(ins) {
					continue
				}
				sid := ins[o.I].SessionID
				for _, line := range strings.Split(o.Out, "\n") {
					q := cleanQuestion(line)
					if q == "" {
						continue
					}
					// 英文关键词通道只收英文行：免费档模型偶尔无视提示词写回中文（实测 Spark 4B
					// 26 行里 9 行中文），而中文短语在 doc2query-en 里永远匹配不上英文查询 ——
					// 更糟的是它会把覆盖率刷成"已覆盖"，doctor 的缺口直接归零（又一个骗人的数字）。
					if source == "doc2query-en" {
						if !store.IsEnglishQuery(q) {
							nonEn++
							continue
						}
						if countEn(sid) >= enKeywordsPerSession {
							overCap++
							continue
						}
					}
					norm := store.Normalize(q)
					res, err := stmt.Exec(sid, q, norm, store.Bigrams(norm), source, model, time.Now().UnixMilli())
					if err != nil {
						return err
					}
					if n, _ := res.RowsAffected(); n > 0 {
						added++
						if source == "doc2query-en" {
							have[sid] = have[sid] + 1
						}
					} else {
						dup++
					}
				}
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			switch {
			case nonEn > 0 || overCap > 0:
				fmt.Fprintf(cmd.OutOrStdout(), "导入合成问 %d 条（跳过重复 %d · 跳过非英文 %d · 超过每会话上限 %d）\n",
					added, dup, nonEn, overCap)
			default:
				fmt.Fprintf(cmd.OutOrStdout(), "导入合成问 %d 条（跳过重复 %d）\n", added, dup)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&inPath, "in", "/tmp/synth-in.jsonl", "export 产出的画像文件（用它的 <in>-out.jsonl 对位）")
	c.Flags().StringVar(&outPath, "outs", "", "批处理产出的文件（默认把 -in 换成 -out）")
	c.Flags().StringVar(&model, "model", "", "记录用的模型名（可追溯到哪次离线生成）")
	c.Flags().StringVar(&source, "source", "doc2query", "写入哪个通道：doc2query（中文提问）/ doc2query-en（英文关键词，只服务英文查询）")
	return c
}

func synthStatsCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "stats",
		Short: "看合成问覆盖情况",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var q, s int
			if err := db.R().QueryRow(`SELECT COUNT(*), COUNT(DISTINCT session_id) FROM session_queries`).Scan(&q, &s); err != nil {
				return err
			}
			var total int
			if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&total); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "合成问 %d 条，覆盖 %d/%d 个会话（平均 %.1f 条/会话）\n",
				q, s, total, float64(q)/float64(max1(s)))
			// 按来源分开看：doc2query（模型，w=0.8）与 template（模板，w=0.2）是两条独立权重通道
			rows, err := db.R().Query(`SELECT source, COUNT(*), COUNT(DISTINCT session_id) FROM session_queries GROUP BY source ORDER BY 2 DESC`)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var src string
				var n, cov int
				if err := rows.Scan(&src, &n, &cov); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "  %-10s %5d 条 / 覆盖 %d 会话\n", src, n, cov)
			}
			return rows.Err()
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

func max1(n int) int {
	if n == 0 {
		return 1
	}
	return n
}

// cleanQuestion 去掉模型爱加的编号/项目符号/引号。
func cleanQuestion(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, "-*•·0123456789.、) ）")
	s = strings.Trim(s, "\"'“”「」")
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) < 6 || len([]rune(s)) > 80 {
		return ""
	}
	return s
}

func readSynthItems(path string) ([]synthItem, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []synthItem
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var it synthItem
		if err := json.Unmarshal([]byte(line), &it); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, sc.Err()
}

func readSynthOuts(path string) ([]synthOut, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []synthOut
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var o synthOut
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			continue
		}
		out = append(out, o)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].I < out[b].I })
	return out, sc.Err()
}

func trimRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
