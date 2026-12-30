package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/llm"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// llm 命令：把「两段式」的各个步骤（事实层 / 模型写页 / 卡片首写 / 合成问 / 笔记矛盾边 / 周报归纳）自动化。
//
// 为什么要有它（2026-11-28）：这些步骤的管线一律是 export → 外部批处理 → import，
// 而"外部批处理"以前要靠人照着提示一句句抄。后果是它们实际上**没人用** ——
// 能力开着却一直是空的，doctor 只能报缺口。现在把这三步收进一条命令：
//
//	mnemo llm status        # 每一步的：能不能跑 / 缺什么 / 还有多少待处理
//	mnemo llm run           # 立刻跑一遍（export → 调 llm_cmd → import）
//	maintain               # 每轮自动跑一次（MNEMO_LLM_AUTO=0 可关）
//
// 边界：mnemo 自己仍然**不发模型请求** —— 它执行的是你配置的 `llm_cmd`（本地脚本 / 官方 SDK /
// 免费通道随你），所以"花不花钱、花多少"始终由那条命令决定。每轮都限量（见 llmQuota）。

// llmStep 一项两段式能力的三个动作。
type llmStep struct {
	Key   string // internal/tier 的能力键
	Label string // 人看的名字
	// quota/stepEnv：每轮最多处理多少条 + 覆盖它的环境变量
	quota    int
	quotaEnv string
	// pre 是零模型的"先备料"步骤（有卡/有页才能导出素材），export/import 是 `mnemo` 之后的
	// 参数，{in}/{out} 会被替换成临时文件，LIMIT 会被替换成限额
	pre    []string
	export []string
	imp    []string
}

// llmSteps 自动轮的步骤（note-refine 不在这里：它在维护里早就自动跑了，见 runRefineJob）。
//
// 加一步 = 在 internal/tier 登记能力 + 这里加一条 + llmPending 给口径 + 文档；
// 别在注释里写死"几项"（写死过两次，加一步就得全仓改）。
func llmSteps() []llmStep {
	return []llmStep{
		{
			Key: "fact-extract", Label: "事实层", quota: 20, quotaEnv: "MNEMO_LLM_FACT_MAX",
			export: []string{"fact", "build", "--export", "{in}", "--limit", "LIMIT"},
			imp:    []string{"fact", "build", "--import", "{out}", "--from", "{in}"},
		},
		{
			Key: "synth-generate", Label: "合成问", quota: 200, quotaEnv: "MNEMO_LLM_SYNTH_MAX",
			export: []string{"synth", "export", "--out", "{in}", "--limit", "LIMIT"},
			imp:    []string{"synth", "import", "--in", "{in}", "--outs", "{out}", "--model", "llm_cmd"},
		},
		{
			Key: "card-refine", Label: "卡片首写", quota: 30, quotaEnv: "MNEMO_LLM_CARD_MAX",
			// 卡的素材来自已存在的卡：先跑零模型的抽取式建卡，否则第一轮导出是空的
			pre:    []string{"card", "build", "--limit", "LIMIT"},
			export: []string{"card", "build", "--writer", "llm", "--export", "{in}", "--limit", "LIMIT"},
			imp:    []string{"card", "build", "--writer", "llm", "--import", "{out}", "--from", "{in}"},
		},
		{
			Key: "digest", Label: "周报归纳", quota: 1, quotaEnv: "MNEMO_LLM_DIGEST_MAX",
			export: []string{"digest", "--export", "{in}"},
			imp:    []string{"digest", "--import", "{out}", "--from", "{in}"},
		},
		{
			Key: "note-contradict", Label: "笔记矛盾边", quota: 20, quotaEnv: "MNEMO_LLM_CONTRAST_MAX",
			// 素材是"已有 related 边的近邻对"：边得先建出来（零模型的 note links --build 在维护里跑）
			export: []string{"note", "links", "--judge", "--export", "{in}", "--limit", "LIMIT"},
			imp:    []string{"note", "links", "--judge", "--import", "{out}", "--from", "{in}"},
		},
		{
			Key: "rel-extract", Label: "关系层", quota: 20, quotaEnv: "MNEMO_LLM_REL_MAX",
			export: []string{"ent", "rel", "export", "--out", "{in}", "--limit", "LIMIT"},
			imp:    []string{"ent", "rel", "import", "--in", "{out}", "--from", "{in}"},
		},
		{
			Key: "page-llm", Label: "模型写页", quota: 5, quotaEnv: "MNEMO_LLM_PAGE_MAX",
			// 页是聚类派生出来的：没有页就没有素材，先跑零模型的抽取式写页
			pre:    []string{"page", "build", "--max-pages", "LIMIT"},
			export: []string{"page", "build", "--writer", "llm", "--export", "{in}", "--max-pages", "LIMIT"},
			imp:    []string{"page", "build", "--writer", "llm", "--import", "{out}", "--from", "{in}"},
		},
	}
}

// cardRefineMinEvents 与 `card build --writer llm` 的 --min-events 默认值保持一致：
// 事件太少的会话没有"结论"可写，给它们调模型是纯浪费。
const cardRefineMinEvents = 5

// llmQuota 每轮上限：默认值小是有意的 —— 这些步骤花的是用户的钱与时间，
// 维护是"用 agent 时顺带跑"的，绝不能一轮几千条。
func llmQuota(s llmStep) int {
	if v := envIntDefault(s.quotaEnv, s.quota); v > 0 {
		return v
	}
	return s.quota
}

// llmPending 待处理量（口径与该能力的"缺口"一致；不猜）。
func llmPending(db *store.DB, key string) (int, string) {
	switch key {
	case "fact-extract":
		n, err := db.SessionsWithoutFacts(20)
		if err != nil {
			return 0, err.Error()
		}
		return n, "事件数 ≥20 且还没有事实的会话"
	case "rel-extract":
		n, err := db.RelationsBacklog(20)
		if err != nil {
			return 0, err.Error()
		}
		return n, "有卡且事件 ≥20、还没抽过关系的会话"
	case "synth-generate":
		n, err := db.Doc2QueryBacklog()
		if err != nil {
			return 0, err.Error()
		}
		return n, "还没有合成问的会话"
	case "card-refine":
		// 口径必须与导出侧一致：**有卡、lead 还是空、事件数够**（见 store.CardsNeedingRefine）。
		// 只数"没有卡的会话"会得出一个永远跑不动却报有活干的假数字 —— 第一版就这么错过。
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM cards WHERE lead = '' AND events_n >= ?1`,
			cardRefineMinEvents).Scan(&n); err != nil {
			return 0, err.Error()
		}
		return n, "有卡且首屏还空着、事件数够的会话"
	case "digest":
		// 口径：距上次归纳满 7 天，且窗口里有新结论 —— 周报不该每轮 maintain 都跑
		if last, err := db.DigestLastAt(); err == nil && last > 0 {
			if time.Since(time.UnixMilli(last)) < 7*24*time.Hour {
				return 0, "距上次周报不满 7 天"
			}
		}
		since := time.Now().Add(-7 * 24 * time.Hour).UnixMilli()
		notes, _ := db.ListNotes("", "", "", 2000)
		n := 0
		for _, x := range notes {
			if x.UpdatedAt >= since {
				n++
			}
		}
		if n == 0 {
			return 0, "最近 7 天没有新笔记（事实/页也可以，但笔记是周报的主料）"
		}
		return 1, "距上次周报满 7 天且有新结论"
	case "note-contradict":
		n, err := db.NoteContradictPending()
		if err != nil {
			return 0, err.Error()
		}
		return n, "还没判过「结论相反」的近邻笔记对；先跑 mnemo note links --build"
	case "page-llm":
		// 页是聚类产出的派生层：没有页就没什么可写；pinned=1 是人工页，模型不碰
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM pages WHERE pinned = 0`).Scan(&n); err != nil {
			return 0, err.Error()
		}
		return n, "可写的页（pinned 人工页不碰；模型写一次会覆盖抽取式正文）"
	}
	return 0, "未登记"
}

// llmBlocked 三道闸：档位 / 能力开关 / llm_cmd。返回空串表示可以跑。
func llmBlocked(db *store.DB, key string) string {
	if !tier.Usable(db, key) {
		// 被总开关关掉时不能说成「base 档」：用户照提示切 pro 也是一场空。
		if reason := tier.KillReason(key); reason != "" {
			return reason
		}
		return "base 档不调模型（先 mnemo init --tier pro）"
	}
	if !modelcfg.Enabled(db, key) {
		return "能力没开（mnemo model on " + key + "）"
	}
	if !llmChannelReady(db) {
		return "没配 LLM 通道（二选一：mnemo model set llm_cmd '<命令> {in} {out}'，或 llm_endpoint + llm_model）"
	}
	return ""
}

// llmChannelReady 两条通道任一条可用即可。
func llmChannelReady(db *store.DB) bool {
	if strings.TrimSpace(modelcfg.Get(db, "llm_cmd")) != "" {
		return true
	}
	return modelcfg.LLMEndpoint(db).Configured()
}

// llmChannel 这轮实际会走哪条通道（llm_cmd 优先）。
func llmChannel(db *store.DB) string {
	if strings.TrimSpace(modelcfg.Get(db, "llm_cmd")) != "" {
		return "llm_cmd"
	}
	if cfg := modelcfg.LLMEndpoint(db); cfg.Configured() {
		return "endpoint"
	}
	return ""
}

// runBatch 执行"批处理"这一段：两条通道产出同一个 {in,out} JSONL 契约，回写逻辑不用分叉。
//
//   - llm_cmd：把你的命令跑起来（它自己吃 {in} 写 {out}）；
//   - endpoint：逐条调 OpenAI 兼容 chat，把结果写成同样的 {out}。
//
// 端点通道每轮最多 llm_max_calls 次调用（默认 6）：一问一答没有批量的便宜，
// 而 llm_cmd 一条命令能吃一整批 —— 所以两个通道的上限本来就该不同。
func runBatch(ctx context.Context, db *store.DB, in, res string, out io.Writer) (int, error) {
	if tmpl := strings.TrimSpace(modelcfg.Get(db, "llm_cmd")); tmpl != "" {
		bin, args := modelcfg.Run(tmpl, in, res)
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = os.Environ()
		log, err := cmd.CombinedOutput()
		if err != nil {
			return 0, fmt.Errorf("批处理失败：%s", lastLine(err.Error()+" "+string(log)))
		}
		return -1, nil // -1 = 条数由 import 侧的回执决定（批处理一条命令吃一整批）
	}
	cfg := modelcfg.LLMEndpoint(db)
	if !cfg.Configured() {
		return 0, fmt.Errorf("两条通道都没配")
	}
	if cfg.URL != "" && cfg.Key == "" && modelcfg.RemoteEndpoint(cfg.URL) {
		return 0, fmt.Errorf("端点通道缺 key：export %s=…", cfg.KeyEnv)
	}
	lines, err := readJSONLLines(in)
	if err != nil {
		return 0, err
	}
	limit := modelcfg.MaxCalls(db)
	if len(lines) > limit {
		lines = lines[:limit]
	}
	client := llm.New(cfg.URL, cfg.Model, cfg.Key, 120*time.Second)
	f, err := os.Create(res)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	enc := json.NewEncoder(bw)
	done := 0
	failed := 0
	var lastErr error
	for i, l := range lines {
		text, cerr := client.Chat(ctx, batchSystemPrompt, l)
		if cerr != nil {
			// 单条失败不拖垮整批：这一条下轮还在待处理里（会话没产出事实），
			// 而已成功的几十条没必要重花一次钱 —— 实测 29/30 超时就让整轮白跑。
			failed++
			lastErr = fmt.Errorf("第 %d 条：%w", i+1, cerr)
			if err := enc.Encode(map[string]any{"i": i, "ok": false}); err != nil {
				return done, err
			}
			continue
		}
		if err := enc.Encode(map[string]any{"i": i, "ok": true, "out": text}); err != nil {
			return done, err
		}
		done++
	}
	if err := bw.Flush(); err != nil {
		return done, err
	}
	if failed > 0 {
		// 回写仍然要做（done 条是真实产出），但这轮算"部分失败"：报告里要看得见
		return done, fmt.Errorf("%d/%d 条失败（最后一条：%w）", failed, len(lines), lastErr)
	}
	return done, nil
}

// readJSONLLines 把导出的 {"id","payload"} 逐行解成 payload 文本。
func readJSONLLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec struct {
			Payload string `json:"payload"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil || strings.TrimSpace(rec.Payload) == "" {
			continue
		}
		out = append(out, rec.Payload)
	}
	return out, sc.Err()
}

// batchSystemPrompt 端点通道的系统提示：素材里已经带了"要输出什么格式"，
// 这里只压住模型爱解释、爱加前后缀的毛病（导入侧要的是纯结果，加了解释会校验不过）。
const batchSystemPrompt = "你是批处理助手。严格按用户消息里的要求输出结果本身，不要解释、不要寒暄、不要重复要求。"

// llmRunOne 跑一项：export → 你的批处理 → import。任一步失败就停在这一步，不影响其它项。
func llmRunOne(ctx context.Context, db *store.DB, dbPath string, s llmStep, dry bool, out io.Writer) (int, string) {
	pending, why := llmPending(db, s.Key)
	limit := llmQuota(s)
	if pending == 0 {
		return 0, "没有待处理（" + why + "）"
	}
	if dry {
		return 0, fmt.Sprintf("待处理 %d（%s）；本轮最多 %d → 会跑一次：%s",
			pending, why, limit, modelcfg.Get(db, "llm_cmd"))
	}
	dir, err := os.MkdirTemp("", "mnemo-llm-")
	if err != nil {
		return 0, err.Error()
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "in.jsonl")
	res := filepath.Join(dir, "out.jsonl")

	// --db 必须放在子命令**之后**：它是各子命令上的 flag，放在 "fact"/"synth" 前面会被
	// 根命令当成未知 flag（第一版就这么错，报出来的还是 usage 尾巴，看着像别的问题）。
	fill := func(args []string) []string {
		outArgs := make([]string, 0, len(args)+2)
		for _, a := range args {
			a = strings.ReplaceAll(a, "{in}", in)
			a = strings.ReplaceAll(a, "{out}", res)
			if a == "LIMIT" {
				a = fmt.Sprint(limit)
			}
			outArgs = append(outArgs, a)
		}
		return append(outArgs, "--db", dbPath)
	}

	// 1) 备料（零模型，可能是"建卡/聚簇写页"这类在维护里本来也会跑的一步）
	if len(s.pre) > 0 {
		if outp, err := runSelf(ctx, fill(s.pre)); err != nil {
			return 0, "备料失败：" + lastLine(err.Error()+" "+outp)
		}
	}

	// 2) export
	if outp, err := runSelf(ctx, fill(s.export)); err != nil {
		return 0, "导出失败：" + lastLine(err.Error()+" "+outp)
	} else if st, err := os.Stat(in); err != nil || st.Size() == 0 {
		return 0, "没有可导出的素材（已跳过）"
	}

	// 3) 批处理那一段（llm_cmd 或内置端点）：这是"花钱的一步"，
	//    所以只在不处于"没配通道"且能力开着时才会走到这里。
	//    部分失败（个别条目超时）也要回写：已成功的那几条是真花钱换来的。
	done, berr := runBatch(ctx, db, in, res, out)
	if berr != nil && done <= 0 {
		return 0, berr.Error()
	}

	// 4) import
	outp, err := runSelf(ctx, fill(s.imp))
	if err != nil {
		return 0, "回写失败：" + lastLine(err.Error()+" "+outp)
	}
	msg := lastLine(outp)
	if berr != nil {
		msg = berr.Error() + "；" + msg
	}
	if done >= 0 {
		// 端点通道：只处理了 llm_max_calls 条，剩下下一轮（报告要如实，否则看着像全跑完了）
		if done < limit {
			return done, fmt.Sprintf("%s（端点通道本轮 %d 条，上限 llm_max_calls）", msg, done)
		}
		return done, msg
	}
	return limit, msg
}

// runSelf 跑一条子命令，拿它的输出。
//
// 为什么是**进程内**执行（而不是 exec 自己）：exec 版本在 `go test` 下会把测试二进制当 mnemo 跑，
// 于是递归启动整套测试（maintain.go 的 spawnSelf 就撞过这个坑，那边靠可替换变量绕开）。
// 进程内执行顺带解决两件事：不用假设 PATH 上的 mnemo 与被调的 mnemo 是同一个版本；
// 每次少一次 exec（几十毫秒 × 4 项 × 每轮维护）。
func runSelf(ctx context.Context, args []string) (string, error) {
	c := rootCmd()
	var buf bytes.Buffer
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SetContext(ctx)
	c.SetArgs(args)
	err := c.Execute()
	return buf.String(), err
}

// lastLine 从子命令输出里挑一句最有信息量的（错误优先，其次最后一行）。
//
// 为什么不直接取最后一行：cobra 报错会带整段 usage，最后一行往往是"verbose: print additional
// output"之类的 flag 说明 —— 那句对排查毫无用处（第一版就踩到）。
func lastLine(s string) string {
	var last string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if strings.HasPrefix(l, "Error:") || strings.HasPrefix(l, "mnemo:") {
			return l
		}
		last = l
	}
	return last
}

// runLLMAuto 维护里的一步：把开着的两段式能力各跑一轮（限量），返回小结。
//
// 关掉：MNEMO_LLM_AUTO=0（手动 `mnemo llm run` 仍然可用 —— 它只受"没配 llm_cmd"约束）。
func runLLMAuto(ctx context.Context, db *store.DB, dbPath string, out io.Writer) []string {
	if envIntDefault("MNEMO_LLM_AUTO", 1) == 0 {
		return nil
	}
	var notes []string
	for _, s := range llmSteps() {
		if blocked := llmBlocked(db, s.Key); blocked != "" {
			continue // 没开/没配 = 静默跳过（维护不打扰没打算用的人）
		}
		n, msg := llmRunOne(ctx, db, dbPath, s, false, out)
		if n > 0 {
			notes = append(notes, fmt.Sprintf("%s +%d", s.Label, n))
			continue
		}
		if strings.Contains(msg, "失败") {
			notes = append(notes, fmt.Sprintf("%s 失败（%s）", s.Label, msg))
		}
	}
	return notes
}

// llmStatusRow 一项的检查结果（--json 用）。
type llmStatusRow struct {
	Channel    string `json:"channel"` // llm_cmd / endpoint / ""（未配置）
	Key        string `json:"key"`
	Label      string `json:"label"`
	Ready      bool   `json:"ready"`
	Blocked    string `json:"blocked,omitempty"`
	Pending    int    `json:"pending"`
	PendingWhy string `json:"pending_why,omitempty"`
	Quota      int    `json:"quota"`
}

func gatherLLMStatus(db *store.DB) []llmStatusRow {
	rows := make([]llmStatusRow, 0, len(llmSteps()))
	for _, s := range llmSteps() {
		n, why := llmPending(db, s.Key)
		blocked := llmBlocked(db, s.Key)
		rows = append(rows, llmStatusRow{
			Channel: llmChannel(db),
			Key:     s.Key, Label: s.Label, Ready: blocked == "", Blocked: blocked,
			Pending: n, PendingWhy: why, Quota: llmQuota(s),
		})
	}
	return rows
}

func llmCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "llm",
		Short: "两段式模型能力的自动化：status 看缺什么 / run 跑一轮（export → llm_cmd → import）",
		Long: `把「事实层 / 合成问 / 卡片首写 / 模型写页 / 笔记矛盾边 / 周报归纳」这些两段式管线收成一条命令。

  mnemo llm status          # 每一步：能不能跑、缺什么、还有多少待处理
  mnemo llm status --json   # 同上，给界面/agent 用
  mnemo llm run             # 立刻跑一轮（只跑开着的、配了 llm_cmd 的）
  mnemo llm run --only fact-extract,synth-generate
  mnemo llm run --dry       # 只报会做什么，不调模型

之后它是保鲜的一部分：每次维护会自动跑一轮（每项限量，见各 *_MAX 环境变量；
MNEMO_LLM_AUTO=0 关掉）。mnemo 自己不发模型请求，跑的是你配的 llm_cmd。`,
	}
	c.AddCommand(llmStatusCmd(), llmRunCmd())
	return c
}

func llmStatusCmd() *cobra.Command {
	var dbPath string
	var asJSON bool
	c := &cobra.Command{
		Use:   "status",
		Short: "各步两段式能力：能不能跑 / 缺什么 / 待处理多少",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rows := gatherLLMStatus(db)
			out := cmd.OutOrStdout()
			if asJSON {
				return json.NewEncoder(out).Encode(map[string]any{"tier": db.Tier(), "capabilities": rows})
			}
			fmt.Fprintf(out, "档位：%s · 通道：%s\n\n", tierOf(db), llmChannelText(db))
			for _, r := range rows {
				state := "✓ 可以跑"
				if !r.Ready {
					state = "· " + r.Blocked
				}
				fmt.Fprintf(out, "  %-16s %-22s 待处理 %d（%s，每轮最多 %d）\n", r.Key, state, r.Pending, r.PendingWhy, r.Quota)
			}
			fmt.Fprintln(out, "\n跑一轮：mnemo llm run    （维护里也会自动跑；MNEMO_LLM_AUTO=0 关）")
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	return c
}

// llmChannelText 人看的通道描述（含上限，因为"每轮几次调用"直接决定花多少钱）。
func llmChannelText(db *store.DB) string {
	switch ch := llmChannel(db); ch {
	case "llm_cmd":
		return "llm_cmd（你的批处理命令，优先）"
	case "endpoint":
		cfg := modelcfg.LLMEndpoint(db)
		key := "无需 key"
		if modelcfg.RemoteEndpoint(cfg.URL) {
			if cfg.Key == "" {
				key = "key **未设置**（export " + cfg.KeyEnv + "=…）"
			} else {
				key = "key 已设置"
			}
		}
		return fmt.Sprintf("endpoint（%s · %s · %s · 每轮最多 %d 次调用）", cfg.URL, cfg.Model, key, modelcfg.MaxCalls(db))
	default:
		return "未配置（mnemo model set llm_cmd … 或 llm_endpoint + llm_model）"
	}
}

func llmRunCmd() *cobra.Command {
	var dbPath, only string
	var dry bool
	c := &cobra.Command{
		Use:   "run",
		Short: "跑一轮：export → 你的 llm_cmd → import（限量的）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			pick := map[string]bool{}
			for _, k := range strings.Split(only, ",") {
				if k = strings.TrimSpace(k); k != "" {
					pick[k] = true
				}
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Minute)
			defer cancel()
			for _, s := range llmSteps() {
				if len(pick) > 0 && !pick[s.Key] {
					continue
				}
				if blocked := llmBlocked(db, s.Key); blocked != "" {
					fmt.Fprintf(out, "%s：跳过（%s）\n", s.Label, blocked)
					continue
				}
				n, msg := llmRunOne(ctx, db, dbPath, s, dry, out)
				verb := "已处理"
				if dry {
					verb = "会处理"
				}
				if n > 0 {
					fmt.Fprintf(out, "%s：%s %d · %s\n", s.Label, verb, n, msg)
				} else {
					fmt.Fprintf(out, "%s：%s\n", s.Label, msg)
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&only, "only", "", "只跑这几项（逗号分隔，键见 mnemo llm status）")
	c.Flags().BoolVar(&dry, "dry", false, "只报会做什么，不调模型")
	return c
}
