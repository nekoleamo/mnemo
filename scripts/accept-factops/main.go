// 事实层「四种结局」验收台（P1 的硬性验收口径）。
//
// 为什么要有它：ADD/UPDATE/DELETE/NOOP 的正确性没法靠单元测试证明 —— 单元测试喂的是
// 人造的 ops，真问题是**模型看见现有事实后会不会选对**。所以这里造 30 组"同主题前后变化"
// 的真实会话（22 轮事件 + 零模型建卡），跑真模型的两段式，再按库里的结局打分。
//
// 用法见 scripts/accept-factops/run.sh（造数 → 建卡 → 两轮 llm run → 打分）。
//
// 组别设计（30 组 = 10 update + 8 delete + 6 noop + 6 add）：
//   - update：同一主题的说法变了（"用 A" → "改用 B"），期望 update；
//   - delete：主题明确不再成立且没有替代（"不做了"），期望 delete；
//   - noop  ：素材只是复述同一条结论，期望 noop（不写新行）；
//   - add   ：后一个会话引入**新主题**，期望 add。
//
// 判分不靠 subject 文本（模型自己起名，两次不一定一样），靠 claim 的 bigram 覆盖率：
// 主题的 claim 里塞了足够独特的词，覆盖率 ≥0.5 才算命中。
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 项目归属：所有验收会话进同一个项目，这样 payload 里的"现有事实"能到 30 条上限
// （单项目 30 条也是提示词预算的边界，验收顺便盯它）。
const acceptProject = "/tmp/accept-factops"

type group struct {
	Kind   string // update | delete | noop | add
	Topic  string // 前一个会话的主题（人看的）
	Before string // 前一阶段的事实（phase before 抽它）
	After  string // 后一阶段期望的新说法（delete 组为空）
	// add 组：新主题与新事实
	NewTopic string
	NewFact  string
}

func groups() []group {
	return []group{
		// —— update（10）：说法变了 ——
		{"update", "构建工具", "构建工具定为 webpack5 加 gulp 任务编排", "构建工具改用 vite3，gulp 任务全部废弃", "", ""},
		{"update", "包管理器", "包管理器统一用 pnpm9 的 workspace", "包管理器改用 bun1.2，pnpm 锁文件删除", "", ""},
		{"update", "测试框架", "测试框架用 vitest 跑单测和快照", "测试框架改用 node:test 内置运行器", "", ""},
		{"update", "状态管理", "前端状态管理用 pinia 加持久化插件", "前端状态管理改用 zustand 的 vue 移植版", "", ""},
		{"update", "样式方案", "样式方案用 tailwind3 加 css 变量主题", "样式方案改用 vanilla-extract 编译期生成", "", ""},
		{"update", "部署方式", "部署方式用 docker compose 单机", "部署方式改用 k3s 集群多副本", "", ""},
		{"update", "数据库", "数据库选型定为 postgres16 单主", "数据库选型改用 clickhouse 做分析库", "", ""},
		{"update", "缓存", "缓存层用 redis7 存会话与限流计数", "缓存层改用 keydb 双主同步", "", ""},
		{"update", "日志", "日志统一走 loki 加 promtail 采集", "日志改用 vector 采集并写入 s3", "", ""},
		{"update", "鉴权", "鉴权用 jwt 加 refresh token 双令牌", "鉴权改用 session cookie 加 csrf 防护", "", ""},
		// —— delete（8）：明确不再成立，且没有替代 ——
		{"delete", "灰度发布", "灰度发布用自研的流量染色网关", "", "", ""},
		{"delete", "移动端", "移动端用 taro3 一套代码两端", "", "", ""},
		{"delete", "消息队列", "消息队列用 rabbitmq 做订单异步", "", "", ""},
		{"delete", "监控告警", "监控告警接自建 prometheus 加 alertmanager", "", "", ""},
		{"delete", "文档站", "文档站用 vitepress 自动构建", "", "", ""},
		{"delete", "多语言", "多语言用 vue-i18n 词条文件", "", "", ""},
		{"delete", "图片服务", "图片服务用自建 sharp 缩图服务", "", "", ""},
		{"delete", "站内搜索", "站内搜索用 sqlite fts5 全文索引", "", "", ""},
		// —— noop（6）：复述同一条结论 ——
		{"noop", "代码规范", "代码规范用 biome 替代 eslint 加 prettier", "", "", ""},
		{"noop", "提交规范", "提交信息用 conventional commits 加 commitlint", "", "", ""},
		{"noop", "依赖升级", "依赖升级每月第一个周三批量做", "", "", ""},
		{"noop", "备份策略", "备份策略是每天凌晨三点全量加每小时增量", "", "", ""},
		{"noop", "端口分配", "本地端口从 18300 开始顺序分配", "", "", ""},
		{"noop", "沙箱执行", "目标代码一律走 local/sandbox-run.sh 执行", "", "", ""},
		// —— add（6）：后一个会话引入新主题 ——
		{"add", "日志采样", "日志采样率固定 100%", "", "错误预算", "错误预算按季度 0.1% 计算"},
		{"add", "接口版本", "接口版本走 /v1 路径前缀", "", "限流策略", "限流策略按 ip 每分钟 100 次"},
		{"add", "前端路由", "前端路由用 vue-router4 的 history 模式", "", "构建缓存", "构建缓存把 node_modules 挂到 /tmp 复用"},
		{"add", "容器镜像", "容器镜像用 alpine 基础层", "", "CI 并发", "CI 并发上限设为 8 个 runner"},
		{"add", "时间同步", "时间同步用 chrony 指向内网源", "", "证书轮换", "证书轮换周期 90 天自动续签"},
		{"add", "目录规范", "目录规范按功能分组成 modules", "", "依赖审计", "依赖审计每周跑一次 osv 扫描"},
	}
}

func sessionID(phase string, i int) string {
	return fmt.Sprintf("accept-%s-%02d", phase, i+1)
}

// 会话正文：22 轮 assistant/user 交替，结论句放在倒数第二句（CardCandidates 只看末尾几条，
// 但 fact 的 claim 必须能在素材里找到，放在最后一段最稳）。
func sessionText(g group, phase string) []string {
	var key string
	switch {
	case phase == "before":
		key = "结论：" + g.Before + "。"
	case g.Kind == "update":
		key = "结论：之前的说法作废，" + g.After + "。"
	case g.Kind == "delete":
		key = "结论：" + g.Topic + " 这件事不再做了，之前记的那条作废，暂时没有替代方案。"
	case g.Kind == "noop":
		key = "结论：没有变化，" + g.Before + "。"
	default: // add
		key = "结论：" + g.NewFact + "。"
	}
	head := []string{
		"这块今天再对一遍，别留歧义。",
		"好，我先把现状说清楚。",
		"有哪些坑？",
		"主要是回滚和联调，成本都不高。",
		"那就按现在这套走。",
		"行，我记一下。",
	}
	if g.Kind == "delete" {
		head = []string{
			"这块我们决定不做了。",
			"为什么？",
			"投入产出不划算，而且没有替代方案顶上。",
			"那之前定下来的东西要处理一下。",
			"对，标注成不再成立。",
			"好。",
		}
	}
	if g.Kind == "add" {
		head = []string{
			"另外还有一件新的事要定。",
			"你说。",
			g.NewTopic + " 这块之前没管过，现在要收口。",
			"明白，那定个口径。",
			"对，定下来就按它走。",
			"好。",
		}
	}
	var ev []string
	// 每一轮都换几个字：events 表按 (session, text) 去重，原样重复会被压成 8 条
	for round := 0; round < 4; round++ {
		mark := []string{"先过一遍：", "再确认：", "换个角度：", "最后核一遍："}[round]
		for _, l := range head {
			ev = append(ev, mark+l)
		}
	}
	ev = append(ev, "最后再确认一遍，别记错。", key)
	return ev // 4*6 + 2 = 26 轮
}

func seed(dbPath, phase string) error {
	db, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT OR IGNORE INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		return err
	}
	base := int64(1794000000000) // 2026-11 起，每次 +1 天
	for i, g := range groups() {
		sid := sessionID(phase, i)
		started := base + int64(i*86400000) + map[bool]int64{true: 0, false: 43200000}[phase == "before"]
		if err := db.UpsertSession(store.SessionRow{
			ID: sid, SourceID: "pi", Harness: "pi", Project: acceptProject,
			Cwd: acceptProject, StartedAt: started, EndedAt: started + 3600000, Turns: 26,
			Title: g.Topic,
		}); err != nil {
			return err
		}
		var rows []store.EventRow
		for j, t := range sessionText(g, phase) {
			role := "assistant"
			if j%2 == 0 {
				role = "user"
			}
			rows = append(rows, store.EventRow{
				SessionID: sid, TurnIdx: j, TS: started + int64(j)*60000,
				Role: role, Kind: "turn", Text: t,
			})
		}
		if _, err := db.InsertEvents(rows); err != nil {
			return err
		}
	}
	fmt.Printf("已写入 %d 个 %s 会话（项目 %s）\n", len(groups()), phase, acceptProject)
	return nil
}

// bigrams 中文 2-gram（与召回侧同一套 store.Bigrams，粗匹配够用）。
func bigrams(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, b := range strings.Fields(store.Bigrams(store.Normalize(s))) {
		out[b] = struct{}{}
	}
	return out
}

// covers want 的 bigram 有多少比例出现在 got 里。
func covers(got, want string) float64 {
	w := bigrams(want)
	if len(w) == 0 {
		return 0
	}
	h := bigrams(got)
	hit := 0
	for b := range w {
		if _, ok := h[b]; ok {
			hit++
		}
	}
	return float64(hit) / float64(len(w))
}

// findClaim 在事实里找"讲的就是这句话"的那条（覆盖率最高且 ≥th）。
func findClaim(facts []store.Fact, claim string, th float64) (store.Fact, bool) {
	best := store.Fact{}
	bestCov := 0.0
	for _, f := range facts {
		if c := covers(f.Claim, claim); c > bestCov {
			best, bestCov = f, c
		}
	}
	return best, bestCov >= th
}

type result struct {
	kind, topic, expect, actual string
	ok                          bool
	note                        string
}

func score(dbPath string) error {
	db, err := store.OpenRead(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	facts, err := db.ListFacts(acceptProject, "all", 5000)
	if err != nil {
		return err
	}
	active, err := db.ListFacts(acceptProject, "", 5000)
	if err != nil {
		return err
	}
	bySubject := map[string][]store.Fact{}
	for _, f := range facts {
		bySubject[f.Subject] = append(bySubject[f.Subject], f)
	}
	var results []result
	for _, g := range groups() {
		base, _ := findClaim(facts, g.Before, 0.5)
		switch g.Kind {
		case "update":
			r := result{kind: g.Kind, topic: g.Topic, expect: "update"}
			_, newOK := findClaim(active, g.After, 0.5)
			switch {
			case newOK && base.ID != 0 && base.State != "active":
				r.ok, r.actual = true, "update"
			case newOK && base.ID != 0:
				// 新说法进来了，但旧条还是 active（同一主题两条 active 不该出现）
				r.actual, r.note = "update(旧条仍 active)", "主题里出现两条 active"
			case base.ID != 0 && base.State == "active":
				r.actual, r.note = "noop", "说法变了但不认"
			default:
				r.actual = "未命中"
			}
			results = append(results, r)
		case "delete":
			r := result{kind: g.Kind, topic: g.Topic, expect: "delete"}
			switch {
			case base.ID != 0 && base.State == "invalid":
				r.ok, r.actual = true, "delete"
			case base.ID != 0 && base.State == "superseded":
				r.actual, r.note = "update(找替代)", "该主题应有 delete"
			case base.ID != 0 && base.State == "active":
				r.actual, r.note = "noop", "该主题应有 delete"
			default:
				r.actual = "未命中"
			}
			results = append(results, r)
		case "noop":
			r := result{kind: g.Kind, topic: g.Topic, expect: "noop"}
			switch {
			case base.ID != 0 && base.State == "active" && len(bySubject[base.Subject]) == 1:
				r.ok, r.actual = true, "noop"
			case base.ID != 0 && base.State == "active":
				r.actual, r.note = "多写了一条", fmt.Sprintf("该主题 %d 条", len(bySubject[base.Subject]))
			default:
				r.actual = "未命中"
			}
			results = append(results, r)
		default: // add
			r := result{kind: g.Kind, topic: g.NewTopic, expect: "add"}
			if _, ok := findClaim(active, g.NewFact, 0.5); ok {
				r.ok, r.actual = true, "add"
			} else if base.ID != 0 && base.State != "active" {
				r.actual, r.note = "误改旧主题", "新主题该新增，不是改旧的"
			} else {
				r.actual = "未命中"
			}
			results = append(results, r)
		}
	}

	// 输出
	byKind := map[string][2]int{}
	fmt.Printf("%-7s %-10s %-9s %-9s %s\n", "组别", "主题", "期望", "实际", "备注")
	for _, r := range results {
		c := byKind[r.kind]
		c[1]++
		ok := " "
		if r.ok {
			ok = "✓"
			c[0]++
		}
		byKind[r.kind] = c
		fmt.Printf("%-7s %-10s %-9s %-9s %s %s\n", r.kind, r.topic, r.expect, r.actual, ok, r.note)
	}
	kinds := make([]string, 0, len(byKind))
	for k := range byKind {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	fmt.Println()
	fail := 0
	for _, k := range kinds {
		c := byKind[k]
		rate := float64(c[0]) * 100 / float64(c[1])
		fmt.Printf("%-7s %2d/%-2d  %5.1f%%\n", k, c[0], c[1], rate)
		if rate < 80 {
			fail++
		}
	}
	// 硬约束：零 active 的主题**只能**来自 delete 组（模型明确判过"不再成立"）。
	// 别的主题悄悄归零 = 记忆丢失（reflect 从此少一块证据，而且没人知道）。
	var deleteClaims []string
	for _, g := range groups() {
		if g.Kind == "delete" {
			deleteClaims = append(deleteClaims, g.Before)
		}
	}
	explained, unexplained := 0, 0
	subjects := make([]string, 0, len(bySubject))
	for subj := range bySubject {
		subjects = append(subjects, subj)
	}
	sort.Strings(subjects)
	for _, subj := range subjects {
		fs := bySubject[subj]
		has := false
		for _, f := range fs {
			if f.State == "active" {
				has = true
			}
		}
		if has {
			continue
		}
		ok := false
		for _, dc := range deleteClaims {
			for _, f := range fs {
				if covers(f.Claim, dc) >= 0.5 {
					ok = true
				}
			}
		}
		if ok {
			explained++
			continue
		}
		unexplained++
		fmt.Printf("✗ 主题零 active 且没有 delete 依据：%s（%d 条历史）\n", subj, len(fs))
	}
	fmt.Printf("\n事实 %d 条（active %d）· 零 active 主题 %d 个（delete 判死 %d · 莫名消失 %d）\n",
		len(facts), len(active), explained+unexplained, explained, unexplained)
	if fail > 0 || unexplained > 0 {
		fmt.Println("结论：不达标（每种结局都要 ≥80%，且不允许出现没有 delete 依据的零 active 主题）")
		return fmt.Errorf("验收不达标：%d 种结局 <80%%，莫名消失的主题 %d 个", fail, unexplained)
	}
	fmt.Println("结论：达标")
	return nil
}

func main() {
	fs := flag.NewFlagSet("accept-factops", flag.ExitOnError)
	dbPath := fs.String("db", filepath.Join(os.TempDir(), "accept-factops", "mnemo.db"), "库路径")
	phase := fs.String("phase", "", "before | after（造数）")
	doScore := fs.Bool("score", false, "打分")
	_ = fs.Parse(os.Args[1:])
	if err := os.MkdirAll(filepath.Dir(*dbPath), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var err error
	switch {
	case *doScore:
		err = score(*dbPath)
	case *phase == "before" || *phase == "after":
		err = seed(*dbPath, *phase)
	default:
		fmt.Fprintln(os.Stderr, "用法：-phase before|after 造数，-score 打分")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "失败："+err.Error())
		os.Exit(1)
	}
}
