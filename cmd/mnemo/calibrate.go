package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// calibrateCmd 权重校准：给定带真值的评测集，为**当前语料**拟合各族先验权重。
//
// 为什么必须有（docs/通用算法.md 审计表第 4 条）：现在所有先验（笔记 0.4、标识符降权 0.35、
// 页 0.25、文档 0.25、合成问 0.8……）都是在一份**中文 coding-agent 语料**上试出来的。
// 开源后别人换域，这些数字就是错的 —— 但代码里只该有"默认先验"，不该有"唯一答案"。
//
// 三个设计决定：
//  1. **坐标上升**，不是网格：4 个权重 × 7 个候选值 × 3 轮 = 84 次召回，
//     网格是 7^4 = 2401 次。先验函数是近似单调的，坐标上升足够且可复现。
//  2. **必须报留出集**：在 dev 上拟合、在 holdout 上验证。只在 dev 上变好 = 过拟合，
//     这类"校准"比不校准更危险（换个语料数字更好看，实际更差）。
//  3. **默认写可回滚的环境文件，`--apply` 才写库**：环境变量只对当前 shell 生效，
//     MCP 进程根本拿不到 —— 所以"校准真的生效"的路径是 `--apply` 写 meta.weights_json；
//     shell 片段保留给"先试试看"的场景。
type calibParam struct {
	Env    string
	Label  string
	Values []float64
}

// calibParams 可校准的旋钮 = 注册表里声明了候选值的那些（`retrieve.CalibKeys`）。
//
// 为什么不再手写：候选值表手写时和注册表**只能"包含"、无法保证一致**，P0 那次
// `MNEMO_NOTE_W` 死键事故就是两张表漂移的产物（9 个维度里 3 个空转，报告却照报收益）。
// 现在只有一处真相：`internal/retrieve/registry.go` 的 calibRanges。
var calibParams = buildCalibParams()

func buildCalibParams() []calibParam {
	var out []calibParam
	for _, key := range retrieve.CalibKeys() {
		rng, ok := retrieve.CalibRangeOf(key)
		if !ok || len(rng) == 0 {
			continue
		}
		label := key
		if spec, ok := retrieve.WeightSpecOf(key); ok {
			label = spec.Channel
		}
		out = append(out, calibParam{Env: key, Label: label, Values: rng})
	}
	return out
}

func calibrateCmd() *cobra.Command {
	var (
		dbPath       string
		setPath      string
		rounds       int
		limit        int
		outs         string
		topK         int
		applyDB      bool
		excludeFile  string
		vetoSets     []string
		vetoEps      float64
		noVeto       bool
		vetoInSearch bool
		vetoSample   int
	)
	c := &cobra.Command{
		Use:   "calibrate",
		Short: "为当前语料拟合先验权重（dev 拟合 + 留出集验证，产物是可回滚的环境文件）",
		Long: `给当前语料拟合检索先验权重。

为什么要留出集：只在 dev 上变好的"校准"是过拟合 —— 换个语料数字更好看、实际更差。
所以按查询的稳定哈希切成 dev/holdout 两半，只在 dev 上搜索，最后报 holdout 的前后对比。

用法：
  mnemo bench calibrate --set bench/golden/paraphrase-60.jsonl --out bench/weights.conf
  source bench/weights.conf && mnemo bench eval --set bench/golden/paraphrase-60.jsonl

为什么要否决集（--veto-set，可多次）：单集校准被别的任务类型否决过两次（§60.4 合成问
权重 0.8→0.4 掉 notes-20；§65.1 修完死键后 holdout 直接变差）。所以除了主集的留出集，
还可以指定"不许变差"的其它集：任一否决集 MRR 掉超过 --veto-eps，这次校准就不被接受
（--apply 也不会写库）。

用法：
  mnemo bench calibrate --set bench/golden/paraphrase-60.jsonl \
    --veto-set bench/golden/notes-20.jsonl --veto-set bench/golden/needles-950.jsonl \
    --out bench/weights.conf

产物是 ` + "`export MNEMO_xxx=…`" + ` 的 shell 片段（**不写库**）：source 才生效，
换域重跑即可回滚。默认值仍是各处的先验，注释里写明出处（中文 coding-agent 语料）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cases, err := readGolden(setPath)
			if err != nil {
				return err
			}
			var valid []goldenQuery
			for _, g := range cases {
				if g.Expect != "" && !g.LabelIssue {
					valid = append(valid, g)
				}
			}
			if len(valid) < 10 {
				return fmt.Errorf("有效查询只有 %d 条（<10 无法切 dev/holdout）", len(valid))
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rc := retrieve.New(db)
			out := cmd.OutOrStdout()
			// 排除表：校准和 eval 必须用同一套口径。出题/分析会话的正文里原样含有评测问题，
			// 不排除的话它们永远占住 rank1 —— 那不是"权重不好"，是分母被污染了（§40/§59.5）。
			excludes, xerr := loadExcludes(excludeFile)
			if xerr != nil {
				// 读不到表就不写库：没有排除口径的分数是被污染的分母算出来的，拿它校出来的
				// 权重会永久生效（所有进程按它召回）。注意拒写发生在校准**之前** ——
				// `--apply` 配 `--out` 时两个产物都不会生成（2026-12-12 审查）。
				if applyDB {
					return fmt.Errorf("排除表 %s 读不到（%v）：不写库 —— 没有排除口径的分数是被污染的；确需空口径就 --exclude-file 指一张（可为空的）表", excludeFile, xerr)
				}
				warnExcludeMissing(cmd.ErrOrStderr(), excludeFile, xerr)
			}

			// 稳定切分：按查询文本哈希，同一个查询永远落在同一侧（可复现）
			var dev, holdout []goldenQuery
			for _, g := range valid {
				if fnv1a(g.Q)%2 == 0 {
					dev = append(dev, g)
				} else {
					holdout = append(holdout, g)
				}
			}

			score := func(set []goldenQuery) (mrr, h1, h3, h8 float64) {
				var sumRR float64
				for _, g := range set {
					// NoLog：校准是机器批量问，不写 query_log（同 bench eval 的口径）
					hits, _, err := rc.Recall(cmd.Context(), g.Q, retrieve.Options{
						Limit: topK, Snippet: 200, Exclude: excludes, ExcludeSince: 0, NoLog: true})
					if err != nil {
						continue
					}
					for i, h := range hits {
						if strings.HasPrefix(h.SessionID, prefix8(g.Expect)) {
							sumRR += 1.0 / float64(i+1)
							switch {
							case i == 0:
								h1++
							}
							if i < 3 {
								h3++
							}
							if i < 8 {
								h8++
							}
							break
						}
					}
				}
				n := float64(len(set))
				return sumRR / n, h1 / n, h3 / n, h8 / n
			}

			// 起点必须是**生产默认值**（注册表里的那个数），不是候选表的中位数：
			// 从人为起点出发报出的"提升"不是相对现在产品的收益。
			cur := map[string]float64{}
			for _, p := range calibParams {
				def, ok := calibDefaultOf(p.Env)
				if !ok {
					return fmt.Errorf("校准旋钮 %s（%s）不在注册表里或默认值不是数字 —— 没人读的键会让这个维度空转", p.Env, p.Label)
				}
				cur[p.Env] = envFloatDefault(p.Env, def)
			}
			apply := func(vals map[string]float64) {
				for k, v := range vals {
					_ = os.Setenv(k, trimFloat(v))
				}
			}
			// retrieve 用 os.Getenv 读权重，所以校准必须真设环境变量；退出时必须还原，
			// 否则同一进程里后续的命令/测试会带着校准值跑（rename 后 TestConfigWeights 就被污染过）。
			defer snapshotEnv()()
			apply(cur)

			// 默认否决集：单集校准骗过我们两次（§60.4 / §65.1），所以默认就带 —— 除非显式给了
			// --veto-set 或关了 --no-veto。只挑"主集同目录里真实存在"的集（别人克隆下来可能没有）。
			if len(vetoSets) == 0 && !noVeto {
				for _, name := range defaultVetoSets(setPath) {
					p := filepath.Join(filepath.Dir(setPath), name)
					if _, err := os.Stat(p); err == nil {
						vetoSets = append(vetoSets, p)
					}
				}
				if len(vetoSets) > 0 {
					names := make([]string, 0, len(vetoSets))
					for _, p := range vetoSets {
						names = append(names, filepath.Base(p))
					}
					fmt.Fprintf(out, "默认否决集：%s（--veto-set 覆盖 / --no-veto 关掉）\n", strings.Join(names, "、"))
				}
			}

			devMRR, devH1, devH3, devH8 := score(dev)
			holdMRR, holdH1, holdH3, holdH8 := score(holdout)
			// 否决集：不参与拟合，只用来"否决"这次校准。整集算（不切 dev/holdout）——
			// 它是一道闸，不是第二个拟合目标。
			type vetoSet struct {
				name          string
				cases         []goldenQuery
				before, after moduleScore
			}
			var vetos []vetoSet
			for _, p := range vetoSets {
				vcases, err := readGolden(p)
				if err != nil {
					return err
				}
				var ok []goldenQuery
				for _, g := range vcases {
					if g.Expect != "" && !g.LabelIssue {
						ok = append(ok, g)
					}
				}
				if len(ok) == 0 {
					return fmt.Errorf("否决集 %s 没有可用条目", p)
				}
				m, h1, h3, h8 := score(ok)
				vetos = append(vetos, vetoSet{name: p, cases: ok,
					before: moduleScore{mrr: m, h1: h1, h3: h3, h8: h8}})
			}
			// 搜索期否决：事后否决只能"不接受"，于是每次拟合都白跑（本语料上连续 3 次被否）。
			// 这里给否决集一个**抽样代理**参与坐标上升 —— 候选值必须同时不劣于基线才算"更好"，
			// 结果天然落在可接受区域里。事后仍用**整集**复核（代理只是省时间，不是判据）。
			type guard struct {
				name  string
				cases []goldenQuery
				base  float64
			}
			var guards []guard
			var guardNote []string
			if vetoInSearch {
				for _, v := range vetos {
					cases := sampleStable(v.cases, vetoSample)
					// 基线必须**重新在起点权重下算这份抽样**：抽样集与原集的 MRR 不是同一个数
					// （抽样偏差），拿整集 MRR 当基线会让闸门时松时紧。
					m, _, _, _ := score(cases)
					guards = append(guards, guard{name: v.name, cases: cases, base: m})
					guardNote = append(guardNote, fmt.Sprintf("%s(%d 条抽查)", filepath.Base(v.name), len(cases)))
				}
				if len(guards) > 0 {
					fmt.Fprintf(out, "搜索期否决：%s —— 候选值必须先不劣于基线才被考虑（--veto-in-search=false 关）\n",
						strings.Join(guardNote, "、"))
				}
			}
			vetoOK := func() bool {
				if len(guards) == 0 {
					return true
				}
				for _, g := range guards {
					if m, _, _, _ := score(g.cases); m+vetoEps < g.base {
						return false
					}
				}
				return true
			}

			fmt.Fprintf(out, "语料：%s（dev %d / holdout %d）\n", setPath, len(dev), len(holdout))
			fmt.Fprintf(out, "起点：dev MRR %.3f / %s · holdout MRR %.3f / %s\n",
				devMRR, pct3(devH1, devH3, devH8), holdMRR, pct3(holdH1, holdH3, holdH8))

			for r := 0; r < rounds; r++ {
				improved := false
				for _, p := range calibParams {
					bestV, bestScore := cur[p.Env], devMRR
					for _, v := range p.Values {
						cur[p.Env] = v
						apply(cur)
						if s, _, _, _ := score(dev); s > bestScore+1e-9 && vetoOK() {
							bestScore, bestV = s, v
						}
					}
					cur[p.Env] = bestV
					apply(cur)
					if bestScore > devMRR+1e-9 {
						devMRR = bestScore
						improved = true
					}
					_ = limit
				}
				fmt.Fprintf(out, "  第 %d 轮：dev MRR %.3f\n", r+1, devMRR)
				if !improved {
					break
				}
			}

			newDevMRR, newDevH1, newDevH3, newDevH8 := score(dev)
			newHoldMRR, newHoldH1, newHoldH3, newHoldH8 := score(holdout)
			fmt.Fprintf(out, "\ndev   ：MRR %.3f → %.3f · %s → %s\n",
				devMRR, newDevMRR, pct3(devH1, devH3, devH8), pct3(newDevH1, newDevH3, newDevH8))
			fmt.Fprintf(out, "留出集（过拟合检验）：MRR %.3f → %.3f · %s → %s\n",
				holdMRR, newHoldMRR, pct3(holdH1, holdH3, holdH8), pct3(newHoldH1, newHoldH3, newHoldH8))

			// 否决集重算：任一集掉超过 eps 就不接受（这是"单集校准骗人"的自动闸门）
			for i := range vetos {
				m, h1, h3, h8 := score(vetos[i].cases)
				vetos[i].after = moduleScore{mrr: m, h1: h1, h3: h3, h8: h8}
			}
			if len(vetos) > 0 {
				fmt.Fprintln(out, "\n否决集（不参与拟合，只用来否决这次校准）：")
				for _, v := range vetos {
					mark := "✓"
					if v.after.mrr+vetoEps < v.before.mrr {
						mark = "✗"
					}
					fmt.Fprintf(out, "  %s %-24s MRR %.3f → %.3f · %s → %s\n", mark,
						filepath.Base(v.name), v.before.mrr, v.after.mrr,
						pct3(v.before.h1, v.before.h3, v.before.h8), pct3(v.after.h1, v.after.h3, v.after.h8))
				}
			}

			// 只在"留出集不变差 **且** 否决集都没掉"时才建议应用 —— 否则这次校准就是过拟合
			var vetosSeen []vetoOutcome
			for _, v := range vetos {
				vetosSeen = append(vetosSeen, vetoOutcome{name: v.name, before: v.before, after: v.after})
			}
			accept, verdict := assessCalibration(holdMRR, newHoldMRR, vetosSeen, vetoEps)
			fmt.Fprintf(out, "结论：%s\n", verdict)

			var lines []string
			lines = append(lines, "# 权重校准产物（mnemo bench calibrate 生成）",
				fmt.Sprintf("# 语料：%s", setPath),
				fmt.Sprintf("# dev MRR %.3f → %.3f · holdout MRR %.3f → %.3f",
					devMRR, newDevMRR, holdMRR, newHoldMRR),
				"# 用法：source 本文件（不 source 就是代码里的默认先验）")
			keys := make([]string, 0, len(cur))
			for k := range cur {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				lines = append(lines, fmt.Sprintf("export %s=%s", k, trimFloat(cur[k])))
			}
			if outs != "" {
				if err := os.WriteFile(outs, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
					return err
				}
				fmt.Fprintf(out, "\n已写 %s（source 后生效；删掉即回滚）\n", outs)
			}
			_ = json.Marshal

			// --apply：写进 meta.weights_json（MCP 进程也拿得到），
			// 且只在"holdout 未变差"时写 —— 过拟合的一组数字没有理由进库。
			if applyDB {
				if !accept {
					fmt.Fprintln(out, "未写库：这组权重没过闸门（留出集变差或否决集变差），继续用当前权重。")
					return nil
				}
				if err := applyWeights(db, cur); err != nil {
					return err
				}
				fmt.Fprintln(out, "已写库（meta.weights_json）：之后所有进程按这组权重召回；mnemo config weights clear 可回滚。")
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&setPath, "set", "bench/golden/paraphrase-60.jsonl", "带真值的评测集")
	f.IntVar(&rounds, "rounds", 3, "坐标上升轮数")
	f.IntVar(&limit, "limit", 20, "每条查询取几个候选")
	f.IntVar(&topK, "top-k", 20, "召回上限（决定 hit@k 的分母口径）")
	f.StringVar(&outs, "out", "", "把权重写成 shell 片段（source 生效）")
	f.BoolVar(&applyDB, "apply", false, "把权重写进库（meta.weights_json；MCP 也生效；留出集变差时拒绝写）")
	f.StringVar(&excludeFile, "exclude-file", "bench/golden/exclude-sessions.txt", "评测排除表（与 bench eval 同一份口径）")
	f.StringArrayVar(&vetoSets, "veto-set", nil, "不许变差的否决集（可多次；任一集 MRR 掉超过 --veto-eps 就不接受）")
	f.Float64Var(&vetoEps, "veto-eps", 0.01, "否决集允许的 MRR 抖动（默认 0.01；整集只有 20 条时别调太小）")
	f.BoolVar(&noVeto, "no-veto", false, "不自动加默认否决集（--veto-set 仍生效）")
	f.BoolVar(&vetoInSearch, "veto-in-search", true, "否决集参与坐标上升（抽样代理），而不是只做事后否决")
	f.IntVar(&vetoSample, "veto-sample", 120, "搜索期否决集的抽样条数（0 = 整集，慢很多）")
	return c
}

// defaultVetoSets 主集 → 默认否决集（文件名，与主集同目录）。
//
// 为什么默认就带：单集校准撒谎两次都是"主集变好、别的任务类型崩了"
// （§60.4 合成问权重 0.8→0.4 掉 notes-20；§65.1 拟合把笔记层整条关掉 → notes-20 MRR 1.000→0.000）。
// 让人记得加 --veto-set 是设计问题，能默认拦就默认拦。
//
// 组合原则：复述类主集用 **notes-20 + needles-950**（笔记层承重墙 + 精确召回不许退），
// 精确类主集反过来用 **notes-20 + paraphrase-60**，互相看着。
func defaultVetoSets(primary string) []string {
	switch filepath.Base(primary) {
	case "paraphrase-60.jsonl":
		return []string{"notes-20.jsonl", "needles-950.jsonl"}
	case "needles-950.jsonl":
		return []string{"notes-20.jsonl", "paraphrase-60.jsonl"}
	case "notes-20.jsonl":
		return []string{"paraphrase-60.jsonl", "needles-950.jsonl"}
	case "en-80.jsonl", "en-holdout.jsonl":
		return []string{"needles-950.jsonl", "paraphrase-60.jsonl"}
	}
	return []string{"notes-20.jsonl"}
}

// sampleStable 取最多 n 条（按查询哈希排序后取前 n，稳定可复现）。
//
// 用于"搜索期否决"的抽样代理：9 个旋钮 × 5~7 个候选值 × 3 轮 ≈ 150 次评估，
// 拿整集（needles-950 有 721 条）每次都跑一遍是不现实的；120 条的 MRR 抖动约 ±0.02，
// 与 vetoEps 同量级 —— 所以它只用来**排除明显变差的候选**，最终判定仍用整集。
func sampleStable(cases []goldenQuery, n int) []goldenQuery {
	if n <= 0 || len(cases) <= n {
		return cases
	}
	out := make([]goldenQuery, len(cases))
	copy(out, cases)
	sort.SliceStable(out, func(i, j int) bool { return fnv1a(out[i].Q) < fnv1a(out[j].Q) })
	return out[:n]
}

// moduleScore 一套集的四个数（MRR + hit@1/3/8），否决集与主集共用。
type moduleScore struct{ mrr, h1, h3, h8 float64 }

// vetoOutcome 一个否决集的前后分数。
type vetoOutcome struct {
	name          string
	before, after moduleScore
}

// assessCalibration 这次校准该不该接受。
//
// 两道闸门，顺序有意义：
//  1. 主集的**留出集**不许变差（这是过拟合检验，本来就有）；
//  2. 任一**否决集**的 MRR 掉超过 eps 也不接受 —— 单集校准骗过我们两次（§60.4 合成问
//     权重 0.8→0.4 掉 notes-20；§65.1 holdout 直接变差），所以别的任务类型有一票否决权。
//
// 返回的 verdict 是给人看的一句话（命令会原样打印，`--apply` 也按它决定写不写库）。
func assessCalibration(holdBefore, holdAfter float64, vetos []vetoOutcome, eps float64) (bool, string) {
	var reasons []string
	if holdAfter+1e-9 < holdBefore {
		reasons = append(reasons, fmt.Sprintf("留出集变差（%.3f→%.3f，过拟合）", holdBefore, holdAfter))
	}
	var blockers []string
	for _, v := range vetos {
		if v.after.mrr+eps < v.before.mrr {
			blockers = append(blockers, fmt.Sprintf("%s（MRR %.3f→%.3f）",
				filepath.Base(v.name), v.before.mrr, v.after.mrr))
		}
	}
	if len(blockers) > 0 {
		reasons = append(reasons, "否决集变差 "+strings.Join(blockers, "、"))
	}
	if len(reasons) == 0 {
		return true, "holdout 未变差，可应用"
	}
	// 两条都不过时一次说清（只报第一条会让人以为"修掉这一条就能应用"）
	return false, "不接受这组权重 —— " + strings.Join(reasons, "；")
}

// pct3 把 h1/h3/h8 打成 "h1/h3/h8"（百分号省略，避免行太长）。
func pct3(h1, h3, h8 float64) string {
	return fmt.Sprintf("%.0f/%.0f/%.0f", h1*100, h3*100, h8*100)
}

// snapshotEnv 记下所有校准旋钮当前的环境变量值，返回还原函数。
func snapshotEnv() func() {
	type saved struct {
		key    string
		val    string
		wasSet bool
	}
	var all []saved
	for _, p := range calibParams {
		v, ok := os.LookupEnv(p.Env)
		all = append(all, saved{p.Env, v, ok})
	}
	return func() {
		for _, s := range all {
			if s.wasSet {
				_ = os.Setenv(s.key, s.val)
			} else {
				_ = os.Unsetenv(s.key)
			}
		}
	}
}

// calibDefaultOf 取注册表里的生产默认值（字面量），校准的起点必须是它。
//
// 与注册表共用一份数字：默认值改了这里自动跟上，不会出现"校准从一个人造起点出发"。
func calibDefaultOf(key string) (float64, bool) {
	spec, ok := retrieve.WeightSpecOf(key)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(spec.Default), 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

// envFloatDefault 读环境变量里的浮点数（没有就用默认）。
func envFloatDefault(key string, def float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		var f float64
		if _, err := fmt.Sscanf(v, "%g", &f); err == nil {
			return f
		}
	}
	return def
}

// trimFloat 打印浮点数时去掉多余的 0（0.40 → 0.4，60.00 → 60）。
func trimFloat(f float64) string {
	s := fmt.Sprintf("%.2f", f)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

// prefix8 取前 8 个字符（不足 8 就全取）。
//
// 为什么不用 g.Expect[:8]：会话 id 长度不保证 ≥8（测试夹具里就是 "s-cal-a"），
// 切片越界会 panic —— 这是评测脚本最容易被真实数据打脸的地方。
func prefix8(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// fnv1a 稳定哈希（dev/holdout 切分用；不能依赖 map 迭代顺序）。
func fnv1a(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}
