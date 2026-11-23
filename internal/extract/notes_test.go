package extract

import (
	"strings"
	"testing"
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
		{"纯路径不要", "/home/dev/project/internal/store/schema_v11.sql", ""},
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
