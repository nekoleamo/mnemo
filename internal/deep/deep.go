// Package deep 深挖重排（listwise）：把候选会话交给模型排序。
//
// 为什么是显式开关、且走 llm_cmd：
//   - 实测 16 s/查询（docs/bench-tuning.md §43），进不了 14~51 ms 的主链路预算，
//     更不能进 inject（每轮都跑）；
//   - mnemo 自己永不发模型请求（base 零模型是硬承诺）—— 所以重排也走
//     "写 payload → 外部批处理 → 读回" 这条与 note refine 完全相同的路。
//
// 为什么放在 internal 而不是 cmd：两个入口要用同一份实现 ——
// `mnemo recall --deep`（人主动敲）与 MCP 的 `deep:true`（agent 主动要）。
// 分在两处迟早分叉（本项目已经因为"两份实现"踩过项目短名对不上的坑）。
package deep

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/rank"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// Ready 三道前提：pro 档 + 能力 deep-rerank 显式开启 + 配了 llm_cmd。
// 缺一条就报清楚哪条缺（不要静默降级成普通召回 —— 那样人以为深挖了）。
func Ready(db *store.DB) (string, error) {
	if !tier.Usable(db, "deep-rerank") {
		// 被总开关关掉时切 pro 也不生效，不能归因成「需要 pro 档」（2026-12-30 审查）。
		if reason := tier.KillReason("deep-rerank"); reason != "" {
			return "", fmt.Errorf("%s", reason)
		}
		return "", fmt.Errorf("deep 需要 pro 档（它要调模型）：mnemo init --tier pro，或临时 MNEMO_TIER=pro")
	}
	if !modelcfg.Enabled(db, "deep-rerank") {
		return "", fmt.Errorf("deep 未开启：mnemo model on deep-rerank（或临时 MNEMO_DEEP=1）")
	}
	tmpl := modelcfg.Get(db, "llm_cmd")
	if tmpl == "" {
		return "", fmt.Errorf("deep 要配批处理命令（读 JSONL 的 payload 字段、写 out 字段）：\n" +
			"  mnemo model set llm_cmd 'your-batch --in {in} --field payload --prompt \"{text}\" --out {out}'")
	}
	return tmpl, nil
}

// Rerank 对候选 hits 做 listwise 重排，返回重排后的 hits（长度不变）。
//
// 失败一律**降级**（返回原序 + 一句原因）：深挖是增强，不能把一次正常召回变成报错。
func Rerank(ctx context.Context, tmpl, q string, hits []retrieve.Hit, timeout time.Duration) ([]retrieve.Hit, string) {
	if len(hits) < 2 {
		return hits, ""
	}
	cands := make([]rank.Cand, 0, len(hits))
	for _, h := range hits {
		cands = append(cands, rank.Cand{SID: h.SessionID, Title: h.Title})
	}
	payload := rank.Prompt(q, cands)
	out, err := RunLLMBatch(ctx, tmpl, []string{payload}, timeout)
	if err != nil {
		return hits, "深挖重排跳过：" + err.Error()
	}
	if len(out) == 0 {
		return hits, "深挖重排跳过：批处理没有任何输出"
	}
	order := rank.ParseOrder(out[0], len(cands))
	if len(order) == 0 {
		return hits, "深挖重排跳过：模型没给出可用编号（原始输出：" + tail(out[0], 80) + "）"
	}
	reordered := rank.Reorder(cands, order)
	byID := make(map[string]retrieve.Hit, len(hits))
	for _, h := range hits {
		byID[h.SessionID] = h
	}
	res := make([]retrieve.Hit, 0, len(reordered))
	for _, c := range reordered {
		if h, ok := byID[c.SID]; ok {
			res = append(res, h)
		}
	}
	return res, fmt.Sprintf("深挖重排：%d 条候选按模型判断重排（模型给回 %d 个编号）", len(cands), len(order))
}

// Gate 决定一条查询要不要真的去调模型（返回 skip=true 时带上原因）。
//
// 现在只有一层：形状挡板（rank.ShapeSkip）。它不是"优化"，是**止损** ——
// 实测 title-only listwise 在精确标识符查询上会掉 14 条 @1（docs/bench-tuning.md §55.5）。
// 挡板只减不增：判错最多是"该深挖的时候没深挖"，等于回到不开 deep 的现状。
func Gate(q string, hits []retrieve.Hit) (bool, string) {
	if skip, why := rank.SkipDeep(q); skip {
		return true, why + "（title-only listwise 在这类查询上是减分，跳过；docs/bench-tuning.md §55.5）"
	}
	if len(hits) < 2 {
		return true, "候选不足 2 条，跳过"
	}
	return false, ""
}

// RunLLMBatch 跑配置好的批处理命令：payload 逐行写入 in.jsonl，读回 out.jsonl 的 `out`/
// `result` 字段（免费通道脚本与 OpenAI 兼容脚本都按这个字段名回）。
//
// 为什么一个批只能跑一批而不是"一次一题"：免费通道的启动开销比推理还大（实测 p50 58 s
// 抖动主要来自排队），所以 bench 一次把所有题塞进去；单题时才只有 1 条。
func RunLLMBatch(ctx context.Context, tmpl string, payloads []string, timeout time.Duration) ([]string, error) {
	dir, err := os.MkdirTemp("", "mnemo-deep-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "in.jsonl")
	resPath := filepath.Join(dir, "out.jsonl")
	f, err := os.Create(in)
	if err != nil {
		return nil, err
	}
	enc := json.NewEncoder(f)
	for i, p := range payloads {
		if err := enc.Encode(map[string]any{"id": i, "payload": p}); err != nil {
			f.Close()
			return nil, err
		}
	}
	f.Close()

	bin, args := modelcfg.Run(tmpl, in, resPath)
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := exec.CommandContext(cctx, bin, args...)
	runErr := error(nil)
	if b, err := c.CombinedOutput(); err != nil {
		// 批处理里常有"部分条目失败"（429/超时）：命令以非 0 退出，但结果文件里
		// 大部分条目是好的。整批丢掉等于白烧一遍通道时间和钱 —— 只要结果文件能解析，
		// 就按"部分可用"处理，把失败条数报出来（调用方会把它算成"没给出编号"）。
		if _, statErr := os.Stat(resPath); statErr != nil {
			return nil, fmt.Errorf("批处理命令失败：%w（输出尾部：%s）", err, tail(string(b), 200))
		}
		runErr = fmt.Errorf("%w（部分条目失败，已用其余结果；尾部：%s）", err, tail(string(b), 160))
	}
	rf, err := os.Open(resPath)
	if err != nil {
		return nil, fmt.Errorf("批处理没写结果文件：%w", err)
	}
	if runErr != nil {
		fmt.Fprintf(os.Stderr, "⚠ 批处理有失败条目：%v\n", runErr)
	}
	defer rf.Close()
	sc := bufio.NewScanner(rf)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	byID := make(map[int]string, len(payloads))
	var order []int
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			ID     *int   `json:"id"`
			Out    string `json:"out"`
			Result string `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			continue
		}
		text := row.Out
		if text == "" {
			text = row.Result
		}
		if row.ID == nil {
			byID[len(order)] = text
			order = append(order, len(order))
			continue
		}
		byID[*row.ID] = text
		order = append(order, *row.ID)
	}
	out := make([]string, 0, len(payloads))
	for i := range payloads {
		if text, ok := byID[i]; ok {
			out = append(out, text)
		} else {
			out = append(out, "") // 保留位次：少一条不该让后面整体错位
		}
	}
	if len(order) == 0 {
		return nil, fmt.Errorf("结果文件为空")
	}
	return out, nil
}

// tail 取字符串末尾 n 个字符（报错信息里带一点原文即可，不要把整段模型输出吐出来）。
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return "…" + string(r[len(r)-n:])
	}
	return s
}
