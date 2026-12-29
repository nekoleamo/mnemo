package modelcfg

import (
	"github.com/nekoleamo/mnemo/internal/tier"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 这组测试守的是同一件事：**配置优先级**。它是"某个功能悄悄开着在花钱"的唯一防线 ——
// 优先级写反了（meta 压过环境变量）就会出现"我明明 export 关掉了它还在跑"。
// clearCapEnv 隔离 MNEMO_CAP_* 总开关（外部消融环境会让 Enabled 全返回 false）。
func clearCapEnv(t *testing.T) {
	t.Helper()
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
}

func testDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatalf("建库: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestGetSetPrecedence 环境变量 > meta > 空；Set("") 是清除。
func TestGetSetPrecedence(t *testing.T) {
	db := testDB(t)
	t.Setenv("MNEMO_EMBED_URL", "")

	if got := Get(db, keyEmbedURL); got != "" {
		t.Fatalf("空库应为空，得到 %q", got)
	}
	if err := Set(db, keyEmbedURL, "http://127.0.0.1:18201"); err != nil {
		t.Fatal(err)
	}
	if got := Get(db, keyEmbedURL); got != "http://127.0.0.1:18201" {
		t.Fatalf("meta 应生效，得到 %q", got)
	}
	// 环境变量压过 meta（临时试跑不该改库）
	t.Setenv("MNEMO_EMBED_URL", "https://example.com/v1")
	if got := Get(db, keyEmbedURL); got != "https://example.com/v1" {
		t.Fatalf("环境变量应压过 meta，得到 %q", got)
	}
	// 空白的环境变量不算设置（常见于 export X= 的写法）
	t.Setenv("MNEMO_EMBED_URL", "   ")
	if got := Get(db, keyEmbedURL); got != "http://127.0.0.1:18201" {
		t.Fatalf("空白环境变量应回落 meta，得到 %q", got)
	}
	// 清除
	if err := Set(db, keyEmbedURL, ""); err != nil {
		t.Fatal(err)
	}
	if got := Get(db, keyEmbedURL); got != "" {
		t.Fatalf("Set(\"\") 应清除，得到 %q", got)
	}
}

// TestSetRejectsUnknownKey 未知配置项必须报错：静默写进 meta 等于"存了一个永远没人读的键"
// （这正是 bench calibrate 死键那类事故的同族）。
func TestSetRejectsUnknownKey(t *testing.T) {
	db := testDB(t)
	err := Set(db, "embed_url_typo", "x")
	if err == nil || !strings.Contains(err.Error(), "未知配置项") {
		t.Fatalf("应报未知配置项：%v", err)
	}
	if !strings.Contains(err.Error(), "embed_model") {
		t.Fatalf("报错应列出可用键：%v", err)
	}
	for _, k := range Keys() {
		if !ValidKey(k) {
			t.Fatalf("%q 应合法", k)
		}
	}
}

// TestEnabled 开关的三层优先级 + 默认关。
func TestEnabled(t *testing.T) {
	clearCapEnv(t)
	db := testDB(t)
	t.Setenv("MNEMO_VECTOR", "")
	t.Setenv("MNEMO_DEEP", "")

	// note-refine 没有环境变量开关，默认关（"装了没用"不能悄悄花钱）
	if Enabled(db, "note-refine") {
		t.Fatal("note-refine 默认应关")
	}
	if err := SetEnabled(db, "note-refine", true); err != nil {
		t.Fatal(err)
	}
	if !Enabled(db, "note-refine") {
		t.Fatal("写了 meta 应生效")
	}
	if err := SetEnabled(db, "note-refine", false); err != nil {
		t.Fatal(err)
	}
	if Enabled(db, "note-refine") {
		t.Fatal("写 0 应关掉")
	}

	// 有环境变量开关的能力：0/off/false 都算关，其余非空算开
	for _, off := range []string{"0", "off", "OFF", "false"} {
		t.Setenv("MNEMO_VECTOR", off)
		if Enabled(db, "vector-embed") {
			t.Fatalf("MNEMO_VECTOR=%q 应关", off)
		}
	}
	t.Setenv("MNEMO_VECTOR", "1")
	if !Enabled(db, "vector-embed") {
		t.Fatal("MNEMO_VECTOR=1 应开")
	}
	// 环境变量压过 meta
	if err := SetEnabled(db, "vector-embed", false); err != nil {
		t.Fatal(err)
	}
	if !Enabled(db, "vector-embed") {
		t.Fatal("环境变量应压过 meta")
	}
	t.Setenv("MNEMO_VECTOR", "")
	if Enabled(db, "vector-embed") {
		t.Fatal("环境变量清空后应看 meta（此时是 0）")
	}
}

// TestCapsAndFields `mnemo model ls` 的两张表：能力排序 + 配置项（key 永不入库）。
func TestCapsAndFields(t *testing.T) {
	db := testDB(t)
	t.Setenv("MNEMO_VECTOR", "")
	caps := Caps(db)
	if len(caps) == 0 {
		t.Fatal("能力表不该为空")
	}
	for i := 1; i < len(caps); i++ {
		if caps[i-1].Key > caps[i].Key {
			t.Fatalf("能力表应按 key 排序：%s 在 %s 前", caps[i-1].Key, caps[i].Key)
		}
	}
	var found bool
	for _, c := range caps {
		if c.Key == "vector-embed" {
			found = true
			if len(c.Fields) == 0 || c.Switch != "MNEMO_VECTOR" {
				t.Fatalf("vector-embed 应带配置项与开关：%+v", c)
			}
		}
		if c.Enabled != Enabled(db, c.Key) {
			t.Fatalf("%s 的 Enabled 与 Enabled() 不一致", c.Key)
		}
	}
	if !found {
		t.Fatalf("能力表应含 vector-embed：%+v", caps)
	}

	// 8 个：embedding 三项 + LLM 五项（批处理命令 / 端点三项 / 每轮调用上限）。
	// 端点那组是 2026-11-28 加的（方案 C：不想写批处理脚本的人配三条就能用）。
	fields := Fields(db)
	if len(fields) != 8 {
		t.Fatalf("应有 8 个配置项：%+v", fields)
	}
	for _, f := range fields {
		if (f.Key == keyEmbedKeyEnv || f.Key == keyLLMKeyEnv) && !f.Secret {
			t.Fatalf("%s 必须标 Secret（只存变量名，key 本身永不入库）", f.Key)
		}
	}
	// 端点通道要两条齐了才算可用（空进空出，不许有默认值）
	if (Endpoint{}).Configured() {
		t.Fatal("空端点不该判为可用")
	}
	if !(Endpoint{URL: "http://x/v1", Model: "m"}).Configured() {
		t.Fatal("地址+模型都有应判可用")
	}
}

// TestRun 批处理命令模板的实例化（{in}/{out} 占位）。
func TestRun(t *testing.T) {
	bin, args := Run("python3 batch.py --in {in} --out {out} --n 8", "/tmp/a.jsonl", "/tmp/b.jsonl")
	if bin != "python3" {
		t.Fatalf("可执行文件解析错：%q", bin)
	}
	want := []string{"batch.py", "--in", "/tmp/a.jsonl", "--out", "/tmp/b.jsonl", "--n", "8"}
	if strings.Join(args, " ") != strings.Join(want, " ") {
		t.Fatalf("参数解析错：%v，期望 %v", args, want)
	}
	if bin, args := Run("   ", "a", "b"); bin != "" || args != nil {
		t.Fatalf("空模板应返回空：%q %v", bin, args)
	}
	// 没有占位符时原样透传（不是报错）
	if _, args := Run("llm-cli --flag", "a", "b"); len(args) != 1 || args[0] != "--flag" {
		t.Fatalf("无占位符应原样透传：%v", args)
	}
}

// TestEveryProCapHasSpec 表 ↔ 配置表对齐：tier 里登记为 pro 的每项能力都必须有 spec。
//
// 守的是 2026-12-04 之前那个形态：配置信息散在 capFields / capSwitchEnv / cmd 的 switch 里，
// 加一条能力只改了一部分，于是 `model ls` 说 digest「没有开关与配置」，
// 同一个进程里 `model on digest` 又提示缺 4 项 —— 同一份真相两个说法。
func TestEveryProCapHasSpec(t *testing.T) {
	caps := tier.ProCaps()
	if len(caps) == 0 {
		t.Fatal("能力表里没有模型能力？")
	}
	for _, c := range caps {
		sp, ok := Spec(c.Key)
		if !ok {
			t.Fatalf("%s 只在 pro 档，但 specs 里没有登记（怎么配/怎么开/怎么探）", c.Key)
		}
		if !validProbe(sp.Probe) {
			t.Fatalf("%s 的探活方式没登记或非法：%q", c.Key, sp.Probe)
		}
		// 要模型的 LLM 家族必须点名配置项，否则 `model on` 不知道该提示什么。
		if sp.Probe == string(ProbeLLM) && len(sp.Fields) == 0 {
			t.Fatalf("%s 走 LLM 通道，但 Fields 为空（model on 就不会提示缺什么）", c.Key)
		}
		if (sp.Probe == string(ProbeEmbed)) != (len(sp.Fields) == len(embedFields)) {
			t.Fatalf("%s：embedding 探活与配置项对不上：probe=%s fields=%v", c.Key, sp.Probe, sp.Fields)
		}
	}
	// 反向：specs 里不许留已经不在 tier 表里的键（能力删了/改名了，这里会烂掉）。
	known := map[string]bool{}
	for _, c := range caps {
		known[c.Key] = true
	}
	for k := range specs {
		if !known[k] {
			t.Fatalf("specs 里的 %q 已经不在 tier.ProCaps 了，删掉它", k)
		}
	}
}

func validProbe(p string) bool {
	switch Probe(p) {
	case ProbeEmbed, ProbeLLM, ProbeRerank, ProbeWritePath:
		return true
	}
	return false
}

// TestEnvOnlyCapIgnoresMeta 开关就是地址本身的通道（rerank-local）不许被 meta 假开。
//
// 为什么钉：`MNEMO_RERANK_URL` 留空时 `retrieve.rerankOn()` 恒为假。
// 如果 Enabled 还认 meta，`model on rerank-local` 就会写下一条谁也不读的 cap_ 键，
// 而 `model ls` 乐呵呵地显示「开」—— 本仓最想避免的那种死键。
func TestEnvOnlyCapIgnoresMeta(t *testing.T) {
	clearCapEnv(t)
	db := testDB(t)
	t.Setenv("MNEMO_RERANK_URL", "")
	if err := db.MetaSet(keyCapPrefix+"rerank-local", "1"); err != nil {
		t.Fatal(err)
	}
	if Enabled(db, "rerank-local") {
		t.Fatal("没配地址时 rerank-local 不该显示为开")
	}
	if err := SetEnabled(db, "rerank-local", true); err == nil {
		t.Fatal("env-only 能力不该允许写 meta 开关（那是一条死键）")
	}
	t.Setenv("MNEMO_RERANK_URL", "http://127.0.0.1:18202/rerank")
	if !Enabled(db, "rerank-local") {
		t.Fatal("配了地址就该是开")
	}
}
