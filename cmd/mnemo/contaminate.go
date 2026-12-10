package main

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// contaminateCmd 污染哨兵：找出"逐字包含 ≥2 条评测问题"但不在排除表里的会话。
//
// 为什么需要它：排除表是**手工维护**的（自动判定会误伤答案会话，见
// bench/golden/exclude-sessions.txt 的说明），而每开一个新的开发会话就可能重新污染 ——
// 一次假反转（0.86 > 0.71）就是这么来的：出题脚本原样落在会话里，
// "提到这个查询"的第一名永远是出题会话，评委看到的全是脚本与调试日志。
//
// 判据刻意保守：**≥2 条不同问题**（1 条可能只是顺带提及）。输出只给会话 id + 命中数 + 标题，
// 不打印查询文本 —— 查询一旦被打印进会话就又污染一层（§23）。
func contaminateCmd() *cobra.Command {
	var dbPath, setPath, excludeFile, expectDir string
	var minHits int
	c := &cobra.Command{
		Use:   "contaminate",
		Short: "污染哨兵：找出疑似出题会话（含 ≥2 条评测问题原文，但不在排除表里）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cases, err := readGolden(setPath)
			if err != nil {
				return err
			}
			var qs []string
			for _, g := range cases {
				if g.Expect == "" || g.LabelIssue {
					continue
				}
				if q := strings.TrimSpace(g.Q); len([]rune(q)) >= 8 { // 短查询（"构建"/"端口"）到处都有，不能当判据
					qs = append(qs, q)
				}
			}
			if len(qs) < minHits {
				fmt.Fprintf(cmd.OutOrStdout(), "（题集里可判定的长问题不足 %d 条，跳过哨兵）\n", minHits)
				return nil
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			excludes, xerr := loadExcludes(excludeFile)
			if xerr != nil {
				warnExcludeMissing(cmd.ErrOrStderr(), excludeFile, xerr)
			}
			// 真值保护：哨兵只说明"这个会话里逐字出现过 ≥min 条问题"，**不等于**该排除 ——
			// 2026-11-26 实测：9 个命中里 8 个正是各套集的 expect_session（用户会在不同会话里问
			// 同一个问题），盲目加排除表 = 删真值。命中真值的一律标出来。
			truth := expectSessionPrefixes(expectDir)

			type hit struct {
				SID, Title string
				N          int
			}
			var hits []hit
			rows, err := db.R().Query(`SELECT s.id, COALESCE(s.title,'') FROM sessions s`)
			if err != nil {
				return err
			}
			type srow struct{ id, title string }
			var all []srow
			for rows.Next() {
				var r srow
				if err := rows.Scan(&r.id, &r.title); err != nil {
					rows.Close()
					return err
				}
				all = append(all, r)
			}
			rows.Close()
			for _, r := range all {
				if hitExcluded(r.id, excludes) {
					continue // 已在排除表里，不用再报
				}
				// 每问一次 SQL：会话内 text 已归一化入库，直接 instr 判定（会话 rowid 有索引，
				// 单会话 1 万事件以内是毫秒级；哨兵一周跑一次，不值得为它加缓存表）。
				n := 0
				for _, q := range qs {
					var c int
					if err := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ? AND instr(text, ?) > 0 LIMIT 1`,
						r.id, q).Scan(&c); err != nil {
						break
					}
					if c > 0 {
						n++
					}
				}
				if n >= minHits {
					hits = append(hits, hit{SID: shortSession(r.id), Title: maskQueries(r.title, qs), N: n})
				}
			}
			sort.Slice(hits, func(a, b int) bool { return hits[a].N > hits[b].N })
			out := cmd.OutOrStdout()
			for _, h := range hits {
				mark := ""
				if truth[h.SID] {
					mark = "  ← **某套集的期望会话**（加进排除表会删真值，先看 train/verify 口径）"
				}
				fmt.Fprintf(out, "%s  含 %d 条问题  %s%s\n", h.SID, h.N, truncRunes(h.Title, 46), mark)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&setPath, "set", "bench/golden/queries-v2.jsonl", "题集（只用 ≥8 字的问题做判据）")
	f.StringVar(&excludeFile, "exclude-file", "bench/golden/exclude-sessions.txt", "已排除的会话表")
	f.IntVar(&minHits, "min", 2, "命中几条不同问题才算疑似出题会话")
	f.StringVar(&expectDir, "expect-dir", "bench/golden", "从哪个目录读各套集的 expect_session（用来标出真值，防误删）")
	return c
}

// maskQueries 把标题里出现的**查询原文**换成……（§23 的污染纪律）。
//
// 为什么必须：这条命令的输出会进当前会话，而会话会立即被索引 —— 打印一次查询原文，
// 就等于把这条 needle 变成"两个会话里都有"（2026-11-26 实测：跑完哨兵，needles 立刻
// 报 1 条真值不唯一，分母从 708 掉到 707，还得重跑基线）。标题本身有用（认得出来是哪个
// 会话），所以只挖掉命中的那几段，不整行删。
func maskQueries(title string, qs []string) string {
	out := title
	for _, q := range qs {
		if q == "" {
			continue
		}
		out = strings.ReplaceAll(out, q, "……")
	}
	return out
}

// expectSessionPrefixes 收集所有评测集的期望会话（8 位前缀）。
//
// 为什么需要：排除表是“删数据”，而哨兵是启发式。两者撞上时，唯一能防住误删的就是
// “它是某道题的真值”这个事实 —— 这个事实只存在于 jsonl 里，不能在人工判断里靠记忆。
func expectSessionPrefixes(dir string) map[string]bool {
	out := map[string]bool{}
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return out
	}
	for _, f := range files {
		rows, err := readGolden(f)
		if err != nil {
			continue
		}
		for _, g := range rows {
			if len(g.Expect) >= 8 {
				out[g.Expect[:8]] = true
			}
			for _, e := range g.ExpectSessions {
				if len(e) >= 8 {
					out[e[:8]] = true
				}
			}
		}
	}
	return out
}
