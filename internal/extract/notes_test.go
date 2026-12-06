package extract

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestExtractMarkers 标记词要能分出 kind，且不把问句/代码当结论。
//
// 这套抽取是**零模型**的：它靠标记词 + 结构信号，不靠理解。
// 所以测试的重点不是"抽得全"，而是"别抽垃圾"——抽漏了顶多少一条笔记，
// 抽进来一条错的会污染召回（笔记权重 0.4，比事件高）。
func TestExtractMarkers(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string // 期望的第一个候选 kind（"" 表示不该有候选）
	}{
		{"根因", "根因是 ux_events_hash 全局唯一，跨会话重复内容入库时会被丢掉（实测丢 10,326 条）", "gotcha"},
		{"约定", "以后改归一化规则必须同时重算笔记的 bigram，否则中文查不到", "convention"},
		{"决定", "已拍板：Go 单二进制 / base 纯词法 / Apache-2.0", "decision"},
		{"待办", "待办：把 page build 的聚类下限从 4 调回 3", "todo"},
		{"问句不要", "这次的根因是不是环境问题？", ""},
		{"过程描述不要", "我来做一下这个重构，先看一下代码", ""},
		{"工具载荷不要", `{"command":"cd ~/Documents/Working/mnemo && go build ./...","根因":"x"}`, ""},
		{"代码行不要", "func TestMigrate(t *testing.T) { if err != nil { t.Fatal(err) } }", ""},
		{"纯路径不要", "/home/dev/project/internal/store/schema.sql", ""},
		{"太短不要", "结论：好", ""},
	}
	for _, c := range cases {
		got := Extract(c.in)
		if c.want == "" {
			if len(got) > 0 {
				t.Fatalf("%s：不该有候选，得到 %+v", c.name, got)
			}
			continue
		}
		if len(got) == 0 {
			t.Fatalf("%s：应该有候选", c.name)
		}
		if got[0].Kind != c.want {
			t.Fatalf("%s：kind 应为 %s，得到 %s（%+v）", c.name, c.want, got[0].Kind, got[0])
		}
		if len(got[0].Why) == 0 {
			t.Fatalf("%s：应该记下命中理由（人工复核要看）", c.name)
		}
	}
}

// TestExtractStripsMarkdown 行首装饰（`##`、`**`、`- `、引用符）要清掉：
// 笔记正文是"一句结论"，留着 Markdown 标记会让人每次都得手动删。
func TestExtractStripsMarkdown(t *testing.T) {
	got := Extract("## 2. 以后新加的绝对线必须同时抬高 -c，只加 -np 是负优化")
	if len(got) == 0 {
		t.Fatal("应该有候选")
	}
	text := got[0].Text
	for _, bad := range []string{"##", "2. "} {
		if strings.HasPrefix(text, bad) {
			t.Fatalf("行首装饰没清掉：%q", text)
		}
	}
	if !strings.Contains(text, "只加 -np 是负优化") {
		t.Fatalf("正文被削掉了：%q", text)
	}
}

// TestExtractConcreteBoost 句子里有具体对象（路径/命令/数字）时分数更高：
// 这是"可执行的结论"与"正确但没用"的分界线。
func TestExtractConcreteBoost(t *testing.T) {
	withObj := Extract("教训：测试文件丢进仓库工作树测不出东西，请放 /tmp 下再跑")
	without := Extract("教训：这件事要注意一下，别太着急了")
	if len(withObj) == 0 || len(without) == 0 {
		t.Fatal("两条都应该有候选")
	}
	if withObj[0].Score <= without[0].Score {
		t.Fatalf("含具体对象的分数应更高：%.2f vs %.2f", withObj[0].Score, without[0].Score)
	}
}

// TestSplitSentences 按句号/分号/换行/列表符切句（不按整行）：
// assistant 常常一段一句，按行切会把整段塞进来（太长）。
func TestSplitSentences(t *testing.T) {
	parts := splitSentences("第一句结论是 A。- 第二句结论是 B；第三句\n第四句")
	if len(parts) != 4 {
		t.Fatalf("应切出 4 段，得到 %d：%v", len(parts), parts)
	}
	if parts[1] != "第二句结论是 B" {
		t.Fatalf("列表符没去掉：%q", parts[1])
	}
}

// TestRejectFragmentsAndCommands 片段与命令行不该被当成"结论"抽出来。
//
// 为什么钉：时间线上一看就发现一半笔记是半句或命令行（"echo '…'"、
// "且路径类查询的 doc 段…）、"）—— 它们在注入里排最前（笔记权重最高），
// 模型会把它们当成"定下来的结论"。2026-11-27 加这道过滤。
//
// 已知边界：**没有标点结尾的截断**（"真要周跑，必须在脚本里显式"）识别不了 ——
// 靠"确实有标记词 + 有具体对象"打分，落到 provisional 等人工过目。别为它加模糊规则：
// 那条规则会同时拒掉"…否则循环依赖"这种合格的结论（实测）。
func TestRejectFragmentsAndCommands(t *testing.T) {
	p := GetProfile("zh-coding")
	if len(p.Markers) == 0 {
		t.Skip("没有 zh-coding 域包")
	}
	reject := []string{
		`echo '--- 运行 filter-repo（工作树必须干净）'`,       // 命令
		`go test ./... 之后发现 schema 不一致要重建`,         // 命令开头
		`且路径类查询的 doc 段能拿 0.13 分压过会话），只留作对照实验（默认关）`, // 以连接词开头
		`必须打的两个补丁（少一个就有控件不变色`,                      // 括号不配对
		`咱们约定：结论必须写进笔记，`,                           // 半句
	}
	for _, s := range reject {
		if c, ok := judgeWith(s, p); ok {
			t.Errorf("不该抽出来（%q → %+v）", s, c)
		}
	}
	accept := []string{
		`约定：内部包不许 import cmd 目录，否则循环依赖`,    // 完整结论
		`根因：沙箱里没有 HOME，go build 会去用户目录找缓存`, // 完整结论
		`结论：embedding 阈值调高会让复述类掉点，保持 0.35`, // 完整结论
	}
	for _, s := range accept {
		if _, ok := judgeWith(s, p); !ok {
			t.Errorf("应当抽出来（%q）", s)
		}
	}
}

// TestExtractSelfContained 2026-12-01 的"自包含性"判据：单拎出来读不懂 / 只是标题 /
// 是任务不是结论的句子一律不收。
//
// 每个用例都是 `note propose --dry` 真实输出里出现过的一条（覆盖 5% → 20% 那轮）。
// 判据不变：**宁可漏，也不要让人一行行删**。
func TestExtractSelfContained(t *testing.T) {
	bad := []struct{ name, in string }{
		{"指代开头", "此时词面覆盖类信号已耗尽，唯一有效的是 cross-encoder 或 LLM 重排"},
		{"强调残留", "过门后默认为 0.9**：固定题集 20 对 → 救回 8、变差 0"},
		{"报告行", "文档：方案 §0 开工卡片 / §10.3 L1 表 / §10.4 顺序 / §10.5 已改"},
		{"提示词字段", "证据: 引用关键代码 2-6 行(必须真实存在,不要编造行号)"},
		{"角色扮演", "以资深财务经理身份执行：数据必须逐项核对、科目规范"},
		{"命令句", "顺带把 §14.8 里过时的「缺省 wails」改成「v0.10.0 起缺省 webapp」"},
		{"状态汇报", "现在到了 A2，这是一个 1.5 天的独立阶段，需要你先决定切入方式"},
		{"列表小标题", "A. 阻断级：不补就不能关（4 项，都很便宜）"},
		{"中文序号标题", "二、挖出的硬约束：成员必须支持 ≥64000 输出 token"},
		{"空壳评价", "修好了，而且确认了实测路径"},
		{"只有标题", "两条必须记住的坑（已写进规则）"},
		{"对话承诺", "以后我不会再反复重装你的 .app 了"},
		{"半截从句", ":53 那次 apply 才改成 475712（512K 封顶）"},
		{"命令注释", "uname -m # 必须 x86_64"},
		{"列表拼接", "Now progress.md 记录 + 里程碑行 + Plan 口径文档"},
	}
	for _, c := range bad {
		if got := Extract(c.in); len(got) > 0 {
			t.Fatalf("%s：不该收（%q → %+v）", c.name, c.in, got)
		}
	}

	// 反例：真正的约定/结论不能被这些判据误伤（`以后…`、规格串、带 "(…)" 的完整句）
	good := []struct{ name, in string }{
		{"以后开头", "以后改归一化规则必须同时重算笔记的 bigram，否则中文查不到"},
		{"规格串", "已拍板：Go 单二进制 / base 纯词法 / Apache-2.0"},
		{"带括号的完整句", "子命令一律参数直传、不经 shell（避免二次转义）"},
		{"行首 Markdown", "## 2. 以后新加的绝对线必须同时抬高 -c，只加 -np 是负优化"},
	}
	for _, c := range good {
		if got := Extract(c.in); len(got) == 0 {
			t.Fatalf("%s：应该收（%q 被误伤）", c.name, c.in)
		}
	}
}

// TestScanCoversManySessions 「按会话分片」的判据：候选要摊到很多会话上，而不是被
// 最近几条长会话吃满。
//
// 依据（2026-12-01）：改成会话分片前是"全局取最近 4000 条事件"，而一条长会话就有上千条 ——
// 实测 accepted 笔记只覆盖 **29/604 个会话（5%）**；分片后同一份库覆盖 219 个会话（36%）。
func TestScanCoversManySessions(t *testing.T) {
	db := openScanDB(t)
	// 造 6 个会话：**0 号会话特别长**（旧实现的 4000 条窗口会被它一个人吃满）
	for i := 0; i < 6; i++ {
		sid := fmt.Sprintf("sess-%02d", i)
		addScanSession(t, db, sid, i)
		events := 3
		if i == 0 {
			events = 40
		}
		// 每个会话用**不同主题**：候选之间也有去重（bigram 覆盖率 ≥0.75 视为同一句），
		// 用同模板造数据会被折叠成一条 —— 那是正确行为，但会掩盖"分片是否覆盖多会话"。
		topics := []string{
			"沙箱里跑构建必须走 local/sandbox-run.sh，不许直跑宿主",
			"提交前必须跑 gofmt，格式不一致会在 CI 上红",
			"数据库迁移一律先 db backup，回了不去的改动不要上",
			"评测必须跑在冻结快照上，活库的数字不具可比性",
			"注入预算默认 1200 字节，超出的条目按名次分配",
			"周回归脚本里必须显式导出重排端点，否则整集掉回不开重排",
		}
		var evs []store.EventRow
		for j := 0; j < events; j++ {
			evs = append(evs, store.EventRow{
				SessionID: sid, TurnIdx: j, TS: int64(1000 + j), Role: "assistant", Kind: "text",
				Text: topics[i] + fmt.Sprintf("（第 %d 次复核）", j),
			})
		}
		if _, err := db.InsertEvents(evs); err != nil {
			t.Fatal(err)
		}
	}
	cands, err := Scan(db, Opt{Limit: 100, MaxPerSession: 1})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, c := range cands {
		got[c.SessionID] = true
	}
	if len(got) != 6 {
		t.Fatalf("6 个会话都应该贡献候选，实际覆盖 %d 个：%v", len(got), got)
	}
}

// openScanDB 建一个临时库（extract 包的测试不能复用 store 包里的测试助手）。
func openScanDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	return db
}

func addScanSession(t *testing.T, db *store.DB, id string, startedAt int) {
	t.Helper()
	if err := db.UpsertSession(store.SessionRow{
		ID: id, SourceID: "pi", Harness: "pi", Project: "/tmp/p", StartedAt: int64(startedAt),
	}); err != nil {
		t.Fatal(err)
	}
}
