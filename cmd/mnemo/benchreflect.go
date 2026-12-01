package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/reflect"
	"github.com/nekoleamo/mnemo/internal/store"
)

// reflectCase `bench reflect` 的一条题：问"当初为什么这么定"，真值是**该出现在证据包里的条目**。
//
// 为什么真值用引用串而不是文件/会话 id：reflect 的输出形态就是「结论 → 事实 → 页 → 过程」
// 四档带引用的清单（`[note:12]` / `[fact:273]` / `[page:1]` / `[sess:01a0000f]`）。
// 判据要能直接对上人看到的东西 —— 换成 id 就要再翻译一层，出问题时分不清是"没找到"还是"没显示"。
//
// `expect` 是**或**关系：同一条决策常常既有笔记也有一条事实（note:12 与 fact:273 说的是同一次退役），
// 命中任意一条就算找到了；这在 `queries.jsonl` 退场的教训之后是硬要求（真值不唯一不等于错）。
type reflectCase struct {
	Q      string   `json:"q"`
	Kind   string   `json:"kind,omitempty"` // 决策 | 实测 | 下线 …（分组用，可为空）
	Expect []string `json:"expect"`         // 形如 ["note:12","fact:273"]
	Note   string   `json:"note,omitempty"` // 出题理由（人看）
}

// reflectAgg 一组题的聚合。
type reflectAgg struct {
	n, h1, h3, h8 int
	rrSum         float64
	items         int // 证据条数之和（"多给"的度量）
	bytes         int
	lats          []int
}

func (a *reflectAgg) mrr() float64 {
	if a.n == 0 {
		return 0
	}
	return a.rrSum / float64(a.n)
}

// reflectEval 跑一遍 reflect 评测集：每条问题 → 证据包 → 期望引用落在第几条。
//
// 抽成纯函数（与 docEval 同一个理由）：测试要能造几条假集断言指标算得对，
// 评测也不能把"机器批量问"写进 query_log。
func reflectEval(cases []reflectCase, build func(q string) (*reflect.Result, error)) (map[string]*reflectAgg, []string, error) {
	stats := map[string]*reflectAgg{}
	var misses []string
	for _, c := range cases {
		kind := c.Kind
		if kind == "" {
			kind = "未分类"
		}
		t0 := time.Now()
		res, err := build(c.Q)
		el := int(time.Since(t0).Milliseconds())
		if err != nil {
			return stats, misses, fmt.Errorf("%s: %w", c.Q, err)
		}
		a := stats[kind]
		if a == nil {
			a = &reflectAgg{}
			stats[kind] = a
		}
		a.n++
		a.lats = append(a.lats, el)
		a.items += len(res.Items)
		a.bytes += res.Bytes
		rank := 0
		for i, it := range res.Items {
			ref := strings.Trim(it.Ref, "[]")
			for _, want := range c.Expect {
				if strings.EqualFold(ref, strings.TrimSpace(want)) {
					rank = i + 1
					break
				}
			}
			if rank > 0 {
				break
			}
		}
		if rank == 1 {
			a.h1++
		}
		if rank > 0 && rank <= 3 {
			a.h3++
		}
		if rank > 0 && rank <= 8 {
			a.h8++
			a.rrSum += 1.0 / float64(rank)
		} else {
			var got []string
			for _, it := range res.Items {
				got = append(got, strings.Trim(it.Ref, "[]"))
				if len(got) >= 5 {
					break
				}
			}
			misses = append(misses, fmt.Sprintf("%-6s %-34s → 期望 %s（实得 %s）",
				kind, truncRunes(c.Q, 32), strings.Join(c.Expect, "/"), strings.Join(got, " ")))
		}
	}
	return stats, misses, nil
}

// benchReflectCmd reflect 的判据：证据包里有没有那条"当初为什么这么定"的记录。
//
// 为什么需要这条命令（2026-12-02）：修 reflect 的证据包时（语言闸不认中英混排 + 结论层
// 按时间正序）判据是现写的临时脚本，修完就扔 —— 下次改 reflect 又得从头造一遍，
// 而且**没法证明没退化**。这里把那份临时判据固化成命令：套集在 bench/golden/reflect-*.jsonl，
// 指标跟 bench eval/doc 同一套读法（hit@k / MRR / 延迟）。
func benchReflectCmd() *cobra.Command {
	var (
		dbPath, setPath, outPath string
		asJSON                   bool
		showMiss                 int
		project                  string
		k, bytesCap              int
	)
	c := &cobra.Command{
		Use:   "reflect",
		Short: "答案层评测：reflect 的证据包里有没有那条记录（真值 = 引用串 note:/fact:/page:）",
		Long: `在自带真值的"为什么这么定"评测集上跑 ` + "`reflect`" + `，报证据 hit@k / MRR / 证据条数 / p50-p95。

套集格式（一行一条 jsonl）：
  {"q":"为什么事件去重键不是全局唯一","kind":"决策","expect":["note:3","note:71"]}

expect 是**或**关系：命中其中任意一条就算找到（同一条决策常常既有笔记也有一条事实）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cases, err := readReflectSet(setPath)
			if err != nil {
				return err
			}
			db, err := store.OpenRead(dbPath)
			if err != nil {
				return fmt.Errorf("打开库 %s: %w", dbPath, err)
			}
			defer db.Close()
			stats, misses, err := reflectEval(cases, func(q string) (*reflect.Result, error) {
				return reflect.Build(cmd.Context(), db, q, reflect.Opt{Project: project, K: k, MaxBytes: bytesCap})
			})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			var keys []string
			for k := range stats {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			tot := &reflectAgg{}
			for _, k := range keys {
				a := stats[k]
				tot.n += a.n
				tot.h1 += a.h1
				tot.h3 += a.h3
				tot.h8 += a.h8
				tot.rrSum += a.rrSum
				tot.items += a.items
				tot.bytes += a.bytes
				tot.lats = append(tot.lats, a.lats...)
			}
			if asJSON {
				rows := make([]map[string]any, 0, len(keys))
				for _, k := range keys {
					a := stats[k]
					rows = append(rows, map[string]any{"kind": k, "n": a.n, "hit1": a.h1, "hit3": a.h3,
						"hit8": a.h8, "mrr": a.mrr(), "avg_items": float64(a.items) / float64(a.n),
						"avg_bytes": a.bytes / a.n})
				}
				return json.NewEncoder(out).Encode(map[string]any{"sets": rows, "misses": misses})
			}
			fmt.Fprintf(out, "%s：%d 条（证据包按引用串判，命中任意一条期望就算找到）\n\n", setPath, tot.n)
			fmt.Fprintln(out, "| 类别 | n | 证据@1 | 证据@3 | 证据@8 | MRR | 平均证据数 | 平均字节 | p50/p95 ms |")
			fmt.Fprintln(out, "|---|---|---|---|---|---|---|---|---|")
			for _, k := range keys {
				a := stats[k]
				fmt.Fprintf(out, "| %s | %d | %d | %d | %d | %.2f | %.1f | %d | %d/%d |\n", k, a.n,
					a.h1, a.h3, a.h8, a.mrr(), float64(a.items)/float64(a.n), a.bytes/a.n,
					pct50(a.lats), pct95(a.lats))
			}
			fmt.Fprintf(out, "| **合计** | %d | %d | %d | %d | %.2f | %.1f | %d | %d/%d |\n", tot.n,
				tot.h1, tot.h3, tot.h8, tot.mrr(), float64(tot.items)/float64(tot.n), tot.bytes/tot.n,
				pct50(tot.lats), pct95(tot.lats))
			if showMiss > 0 && len(misses) > 0 {
				fmt.Fprintln(out, "\n漏的例子：")
				for i, m := range misses {
					if i >= showMiss {
						break
					}
					fmt.Fprintln(out, "  "+m)
				}
			}
			if outPath != "" {
				return os.WriteFile(outPath, []byte(fmt.Sprintf("%d 条 · 证据@1 %d · MRR %.2f\n",
					tot.n, tot.h1, tot.mrr())), 0o644)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&setPath, "set", "bench/golden/reflect-10.jsonl", "评测集（一行一条 jsonl）")
	f.BoolVar(&asJSON, "json", false, "JSON 输出")
	f.IntVar(&showMiss, "show-miss", 8, "打印几条漏证据样例")
	f.StringVar(&project, "project", currentProject(""), "笔记/页的项目偏向（默认与线上同源：cwd 的目录名）")
	f.IntVar(&k, "k", 0, "证据条数上限（0 = reflect 默认 10）")
	f.IntVar(&bytesCap, "bytes", 0, "证据包字节上限（0 = reflect 默认 2400）")
	f.StringVar(&outPath, "out", "", "把摘要写成文件")
	return c
}

// readReflectSet 读 reflect 评测集（跳过空行与 `#` 注释行）。
func readReflectSet(path string) ([]reflectCase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []reflectCase
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var c reflectCase
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("%s: %w（这一行：%s）", path, err, truncRunes(line, 60))
		}
		if strings.TrimSpace(c.Q) == "" || len(c.Expect) == 0 {
			return nil, fmt.Errorf("%s：每条题都必须有 q 与 expect", path)
		}
		out = append(out, c)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s 里没有可用条目", path)
	}
	return out, nil
}
