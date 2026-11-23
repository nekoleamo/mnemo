package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 页标题必须是"抽取式短语"，不能是用户当时的问句 —— 这是本文件所有用例的主轴。
func TestTitleNormalize(t *testing.T) {
	cases := []struct{ in, want string }{
		{"读 ~/proj/docs/方案.md 的顶部", "方案 的顶部"},
		{"Task: 仓库: /Users/x/demo-repo(Go 1.27 微内核)", "仓库: demo-repo(Go 1.27 微内核)"},
		{"**帮我**看一下 ~/.pi/agent/settings.json 里的 defaultModel", "settings 里的 defaultModel"},
		{"  读~/.pi/agent/AGENTS.md  ", "AGENTS"},
	}
	for _, c := range cases {
		if got := titleNormalize(c.in); got != c.want {
			t.Fatalf("titleNormalize(%q)\n got: %q\nwant: %q", c.in, got, c.want)
		}
	}
}

// 最长公共子串的边界落在单词中间时（`demo-repo` → `gent`），碎片必须被丢掉。
func TestSharedPhrasesDropsWordFragments(t *testing.T) {
	titles := []string{
		"仓库 /Users/x/demo-repo 的 CI 失败",
		"修 demo-repo 的 CI 报错",
	}
	ph := sharedPhrases(titles)
	if len(ph) == 0 {
		t.Fatal("两条标题共享 demo-repo 与 CI，不该抽不出来")
	}
	if ph[0] != "demo-repo" {
		t.Fatalf("应抽出完整标识符，得到 %q（%v）", ph[0], ph)
	}
	for _, p := range ph {
		for _, frag := range []string{"gent", "arness", "harness 的"} {
			if p == frag {
				t.Fatalf("碎片 %q 混进候选：%v", frag, ph)
			}
		}
	}
}

// 只被少数成员共享的片段不算"这一簇的主题"。
func TestSharedPhrasesNeedHalf(t *testing.T) {
	titles := []string{"修登录页", "修登录页", "聊聊排期", "聊聊排期"}
	if ph := sharedPhrases(titles); len(ph) > 0 && ph[0] == "聊聊排期" {
		t.Fatalf("只覆盖一半成员的短语不该排在前面：%v", ph)
	}
	// 覆盖到半数的（2/4）应该保留
	found := false
	for _, p := range sharedPhrases([]string{"修登录页", "修登录页", "聊聊排期", "修改排期表"}) {
		if p == "修登录页" {
			found = true
		}
	}
	if !found {
		t.Fatal("覆盖 2/4 成员的短语应保留")
	}
}

// 泛词与路径碎片不能当页标题的组成。
func TestTitleKeywordsFilters(t *testing.T) {
	titles := []string{"修 demo-repo 的 skillhub 安装"}

	got := titleKeywords("agent users plan skillhub https://x.y .pi/agent", titles, "*")
	if len(got) != 1 || got[0] != "skillhub" {
		t.Fatalf("只应留下 skillhub，得到 %v", got)
	}
	// 项目名会前置，关键词里不要再出现（repo 之于 demo-repo）
	if got := titleKeywords("repo repo2", titles, "demo-repo"); len(got) != 1 || got[0] != "repo2" {
		t.Fatalf("项目名子串没被滤掉：%v", got)
	}
	// 还原原词形：defaultmodel → defaultModel
	if got := titleKeywords("defaultmodel", []string{"读 settings.json 并说出 defaultModel 的值"}, "*"); len(got) != 1 || got[0] != "defaultModel" {
		t.Fatalf("没有还原原词形：%v", got)
	}
}

func TestPhraseNoisyAndReadable(t *testing.T) {
	for _, s := range []string{"pi agent", "extension", "只读", "任务"} {
		if !phraseNoisy(s) {
			t.Fatalf("%q 应判为泛词", s)
		}
	}
	for _, s := range []string{"kitty", "Windows端推送", "memory"} {
		if phraseNoisy(s) {
			t.Fatalf("%q 是主题词，不该判泛", s)
		}
	}
	for _, s := range []string{"结论直接作为输出文本返回", "pi update --extensions", "不得修改任何文件"} {
		if phraseReadable(s) {
			t.Fatalf("%q 是半句/命令行残渣，不该通过", s)
		}
	}
	for _, s := range []string{"Windows端推送", "demo-repo", "只回复 PONG"} {
		if !phraseReadable(s) {
			t.Fatalf("%q 是可读短语，应通过", s)
		}
	}
}

// 端到端：时，标题应是成员会话的公共短语 + 关键词，而不是问句。
func TestExtractivePageTitleEndToEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "titles.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec := func(q string, args ...any) {
		if _, err := db.W().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO sources(id, kind, root, enabled) VALUES ('pi','jsonl','/tmp',1)`)
	mustExec(`INSERT INTO sessions(id, source_id, harness, project, started_at, turn_count, title)
		VALUES ('s1','pi','pi','demo',1750000000000,3,'拉取 Windows 端推送并整合网关配置')`)
	mustExec(`INSERT INTO sessions(id, source_id, harness, project, started_at, turn_count, title)
		VALUES ('s2','pi','pi','demo',1750000001000,3,'拉取 Windows 端推送，检查网关')`)
	db.W().Exec(`INSERT INTO page_sessions(page_id, session_id, weight) VALUES (0, 's1', 1)`)

	c := clusterForPage{Title: "windows pull", Keywords: "windows pull gateway", Project: "*", Sessions: []string{"s1", "s2"}}
	got := extractivePageTitle(db, c)
	if got == "" {
		t.Fatal("两条会话共享 Windows 端推送，标题不该为空")
	}
	if !strings.Contains(got, "Windows") {
		t.Fatalf("标题没用上公共短语：%q", got)
	}
	if strings.ContainsAny(got, "？?") || strings.HasSuffix(got, "呀") {
		t.Fatalf("标题不该是问句形态：%q", got)
	}
}
