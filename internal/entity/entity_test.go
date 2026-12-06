package entity

import (
	"strings"
	"testing"
)

// TestExtractKinds 六类各来一条正常样本：抽得到、字面量对、norm 对。
func TestExtractKinds(t *testing.T) {
	text := `向量层用 MNEMO_VECTOR_TIMEOUT_MS 配超时（默认 400），
服务在 127.0.0.1:18201 上，端口 18203 是 reranker。
依赖 github.com/nekoleamo/mnemo/internal/store 与 go-redis-cache；
跑 mnemo doc roots add /repo 之后，看 docs/bench-tuning.md 与 ~/.mnemo/mnemo.db。
模型用 Qwen3-Embedding-0.6B。`
	got := Extract(text)
	byKind := map[string][]string{}
	for _, m := range got {
		byKind[m.Kind] = append(byKind[m.Kind], m.Key)
	}
	want := map[string]string{
		KindEnv:   "MNEMO_VECTOR_TIMEOUT_MS",
		KindPort:  "18201",
		KindPkg:   "github.com/nekoleamo/mnemo/internal/store",
		KindCmd:   "mnemo doc roots add",
		KindPath:  "docs/bench-tuning.md",
		KindModel: "Qwen3-Embedding-0.6B",
	}
	for kind, key := range want {
		if !hasKey(byKind[kind], key) {
			t.Fatalf("%s 应抽到 %q，实际 %v", kind, key, byKind[kind])
		}
	}
	// 端口要能抓到多个（18201 host:port、18203 端口 N）
	if !hasKey(byKind[KindPort], "18203") {
		t.Fatalf("端口 18203 没抽到：%v", byKind[KindPort])
	}
	// norm：去 -/_ + 小写
	for _, m := range got {
		if m.Key == "Qwen3-Embedding-0.6B" && m.Norm != "qwen3embedding0.6b" {
			t.Fatalf("norm 计算不对：%q", m.Norm)
		}
		if m.Snippet == "" {
			t.Fatalf("提及应带 snippet：%+v", m)
		}
	}
}

// TestEntityExtractV1FalsePositives v0 的六类误报一条都不许进（方案 §6 点名的用例）。
//
// 这条是整个抽取器的验收基线：误报一旦进去，`ent find` 的排序就靠"次数"硬压，
// 而误报往往频率最高（`2026` 在任何笔记里都常见）。
func TestEntityExtractV1FalsePositives(t *testing.T) {
	cases := []struct {
		text    string
		badKind string
		badKey  string
	}{
		{"2026-11-29 更新：这天做了 v14 迁移", KindPort, "2026"},
		{"时间 2006 年，版本 2024", KindPort, "2006"},
		{"端口写成 00000 是占位", KindPort, "00000"},
		{"默认 1000 条上限", KindPort, "1000"},
		{"夹具 id 是 aaaa-bbbb-cccc-dddddddddddd", KindPkg, "aaaa-bbbb-cccc-dddddddddddd"},
		{"覆盖所有包：./...", KindPath, "./..."},
		{"监听 //127.0.0.1 这种写法", KindPath, "//127.0.0.1"},
		// 目录串不是路径（没有扩展名）
		{"看 internal/store 这个包", KindPath, "internal/store"},
	}
	for _, c := range cases {
		for _, m := range Extract(c.text) {
			if m.Kind == c.badKind && m.Norm == Norm(c.badKey) {
				t.Fatalf("误报混进来了：%q → %s %q（%+v）", c.text, m.Kind, m.Key, m)
			}
		}
	}
}

// TestExtractPortContexts 端口的三种合法上下文（v1 收紧的核心：只认这三种）。
func TestExtractPortContexts(t *testing.T) {
	ok := []string{"监听 127.0.0.1:18201", "localhost:5432 是库", "端口 8080", "端口是 3000", ":9000 上起服务"}
	for _, s := range ok {
		found := false
		for _, m := range Extract(s) {
			if m.Kind == KindPort {
				found = true
			}
		}
		if !found {
			t.Fatalf("%q 应该抽到一个端口", s)
		}
	}
	bad := []string{
		"2026 年做完了", "id 0000", "共 1234 条", "12:30 开会",
		// 引用串与切片表达式：这两种是真库里最常见的误报来源
		`refs: ["note:12","fact:34"]`, "order = order[:20]", "r[:200]",
	}
	for _, s := range bad {
		for _, m := range Extract(s) {
			if m.Kind == KindPort {
				t.Fatalf("%q 不该抽出端口，得到 %q（时间/年份/计数都不是端口）", s, m.Key)
			}
		}
	}
}

// TestExtractDedup 同一段里同一个实体出现多次只算一条提及（提及去重按 kind+norm）。
func TestExtractDedup(t *testing.T) {
	text := "MNEMO_HOME 是库路径，再说一次 MNEMO_HOME，还有 mnemo-home 也算同一个"
	got := Extract(text)
	n := 0
	for _, m := range got {
		if m.Kind == KindEnv && m.Norm == Norm("MNEMO_HOME") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("同一实体在一段里应只留一条提及，得到 %d 条：%+v", n, got)
	}
}

// TestNormProjectRules norm 与 project 归一化同一套纪律：只影响去重，不改字面量。
func TestNormProjectRules(t *testing.T) {
	for _, c := range []struct{ a, b string }{
		{"foo-proj", "fooproj"},
		{"MNEMO_HOME", "mnemo_home"},
		{"Qwen3-Embedding-0.6B", "qwen3embedding0.6b"},
	} {
		if Norm(c.a) != Norm(c.b) {
			t.Fatalf("Norm(%q)=%q 应等于 Norm(%q)=%q", c.a, Norm(c.a), c.b, Norm(c.b))
		}
	}
}

func hasKey(keys []string, want string) bool {
	for _, k := range keys {
		if strings.TrimSpace(k) == want {
			return true
		}
	}
	return false
}

// TestVersionKind 版本号：认得住真版本，挡得住 IP / 尺寸 / 两段裸数字（B2 的前置，§111.8）。
//
// 为什么这条重要：`version` 是 `replaced_by` 的主力实体（"webapp 从 0.9.1 升到 0.10.0"）。
// 放宽松就会把 `127.0.0`（IP 前缀）、`3.2G`（磁盘占用）当成版本，而那两类在语料里比版本号还多。
func TestVersionKind(t *testing.T) {
	text := "升级到 v0.8.7 了；旧的是 0.9.1，新的是 0.10.0；IP 127.0.0.1；磁盘 3.2G 降到 2.02G；模型 GLM-4.7-Flash"
	got := map[string]bool{}
	for _, m := range Extract(text) {
		if m.Kind == KindVersion {
			got[m.Key] = true
		}
	}
	for _, want := range []string{"v0.8.7", "0.9.1", "0.10.0"} {
		if !got[want] {
			t.Fatalf("漏了版本号 %q（得到 %v）", want, got)
		}
	}
	for _, bad := range []string{"127.0.0", "3.2", "2.02", "4.7"} {
		if got[bad] {
			t.Fatalf("%q 不是版本号（IP/尺寸/模型名内部数字）", bad)
		}
	}
}

// TestConfigVsEnv 配置键与环境的区分：这条区分是上一轮 B2 两类错的直接原因。
//
// 上一轮 24 条边里有 2 条把 `EXCLUDED_DIRS` / `SECRET_PATTERNS`（文件里的常量）当成环境变量，
// 于是"config-backup.ts → EXCLUDED_DIRS"的方向被判反。抽取层先分清楚，关系层才有机会对。
func TestConfigVsEnv(t *testing.T) {
	text := "config-backup.ts 里的 EXCLUDED_DIRS 要加 node_modules；环境变量 MNEMO_HOME 指向库目录；" +
		"VISION_API_KEY 从 ~/.zshenv 导出；常量 FIRST_PARTY_SECTION_ORDER 控制段序"
	byKind := map[string][]string{}
	for _, m := range Extract(text) {
		byKind[m.Kind] = append(byKind[m.Kind], m.Key)
	}
	has := func(kind, key string) bool {
		for _, k := range byKind[kind] {
			if k == key {
				return true
			}
		}
		return false
	}
	if !has(KindConfig, "EXCLUDED_DIRS") || !has(KindConfig, "FIRST_PARTY_SECTION_ORDER") {
		t.Fatalf("代码常量应归 config，得到 config=%v", byKind[KindConfig])
	}
	if !has(KindEnv, "MNEMO_HOME") || !has(KindEnv, "VISION_API_KEY") {
		t.Fatalf("环境变量应归 env，得到 env=%v", byKind[KindEnv])
	}
	if has(KindConfig, "MNEMO_HOME") || has(KindConfig, "VISION_API_KEY") {
		t.Fatalf("环境变量不该同时算 config：%v", byKind[KindConfig])
	}
}

// TestComponentNeedsVocab 组件名只认词表里的（没有词表就一个都不抽）。
//
// 为什么不做成"看起来像项目名就当组件"：非形态实体没有强模式，猜就等于造噪声 ——
// 词表来自本库自己的 project 值（含 ≥3 条会话、去掉通用词），换机器自动跟着变。
func TestComponentNeedsVocab(t *testing.T) {
	text := "fooproj 官网改造完成，acme 是 agent 宿主"
	noVocab := Extract(text)
	for _, m := range noVocab {
		if m.Kind == KindComponent {
			t.Fatalf("没有词表时不该抽组件：%q", m.Key)
		}
	}
	got := map[string]bool{}
	for _, m := range ExtractWith(text, []string{"fooproj", "acme", "notes"}) {
		if m.Kind == KindComponent {
			got[m.Key] = true
		}
	}
	if !got["fooproj"] || !got["acme"] {
		t.Fatalf("词表命中应抽出组件，得到 %v", got)
	}
	// 词表里的 "notes" 不在文本里，不该出现
	if got["notes"] {
		t.Fatal("文本里没有的词不该被抽出来")
	}
	// `fooproj.pub` 这种带点的不算独立 token 命中
	for _, m := range ExtractWith("fooproj.pub 是公钥", []string{"fooproj"}) {
		if m.Kind == KindComponent && m.Key == "fooproj" {
			t.Fatal("词后紧跟字母/点是更长串的一部分，不算组件提及")
		}
	}
}
