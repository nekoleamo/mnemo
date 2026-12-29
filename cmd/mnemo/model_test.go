package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// TestModelConfigAndSwitches 统一配置与开关：写 meta、读回、环境变量优先、默认关。
//
// 这条守的是"所有用到模型的地方都可配置可开关"这条要求 ——
// 散落的开关必然导致"某个功能悄悄开着在花钱"或者"配了却不生效"。
func TestModelConfigAndSwitches(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 默认：需要模型的能力一律关 —— 例外由 tier 的 defaultOnModelCaps 登记理由（今天只有 doc-vector）
	for _, c := range modelcfg.Caps(db) {
		if !c.Enabled {
			continue
		}
		if c.Key == "doc-vector" {
			if err := modelcfg.SetEnabled(db, c.Key, false); err != nil {
				t.Fatal(err)
			}
			continue
		}
		t.Fatalf("%s 应默认关，实际是开", c.Key)
	}

	// 配 llm_cmd 与 embed 三项
	if out, err := runCLI(t, "model", "set", "llm_cmd", "python3 /tmp/batch.py --in {in} --out {out}", "--db", dbPath); err != nil {
		t.Fatalf("set llm_cmd: %v\n%s", err, out)
	}
	if got := modelcfg.Get(db, "llm_cmd"); !strings.Contains(got, "{in}") {
		t.Fatalf("llm_cmd 没写进去：%q", got)
	}
	if err := modelcfg.Set(db, "embed_key_env", "MY_EMBED_KEY"); err != nil {
		t.Fatal(err)
	}
	// key 只存变量名：库里不该出现任何看起来像密钥的值（这里钉住"存的是变量名"）
	if got := modelcfg.Get(db, "embed_key_env"); got != "MY_EMBED_KEY" {
		t.Fatalf("应存变量名，得到 %q", got)
	}

	// 开关：写 meta
	if err := modelcfg.SetEnabled(db, "note-refine", true); err != nil {
		t.Fatal(err)
	}
	if !modelcfg.Enabled(db, "note-refine") {
		t.Fatal("开启后应读到开")
	}
	// 环境变量优先（临时试跑不改库）
	t.Setenv("MNEMO_VECTOR", "0")
	if modelcfg.Enabled(db, "vector-embed") {
		t.Fatal("MNEMO_VECTOR=0 应压过 meta")
	}
	t.Setenv("MNEMO_VECTOR", "")

	// 未知配置项要报错（避免用户以为设成功了）
	if err := modelcfg.Set(db, "不存在的项", "x"); err == nil {
		t.Fatal("未知配置项应报错")
	}
}

// TestModelCmdRequiresPro 开启/测试需要模型的能力时，base 档要被拦下。
func TestModelCmdRequiresPro(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	_, err := runCLI(t, "model", "on", "note-refine", "--db", dbPath)
	if err == nil || !strings.Contains(err.Error(), "需要模型") {
		t.Fatalf("base 档应拒绝开启 note-refine：%v", err)
	}

	t.Setenv("MNEMO_TIER", "pro")
	if out, err := runCLI(t, "model", "on", "note-refine", "--db", dbPath); err != nil {
		t.Fatalf("pro 档应能开启：%v\n%s", err, out)
	}
	// 缺 llm_cmd 时 test 应给出可执行的下一步
	_, err = runCLI(t, "model", "test", "note-refine", "--db", dbPath)
	if err == nil || !strings.Contains(err.Error(), "llm_cmd") {
		t.Fatalf("未配命令时应提示 llm_cmd：%v", err)
	}
	// 配上假命令后 test 通过
	if out, err := runCLI(t, "model", "set", "llm_cmd", "python3 -c pass {in} {out}", "--db", dbPath); err != nil {
		t.Fatalf("set: %v\n%s", err, out)
	}
	if out, err := runCLI(t, "model", "test", "note-refine", "--db", dbPath); err != nil {
		t.Fatalf("配好后 test 应通过：%v\n%s", err, out)
	}
	t.Setenv("MNEMO_TIER", "")
}

// TestMaintainRunsRefineWhenProEnabled pro 档 + 开启 + 配命令时，maintain 会自动改写 pending 笔记；
// base 档即使配了命令也不跑（不许悄悄花钱）。
func TestMaintainRunsRefineWhenProEnabled(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "batch.py")
	// 假批处理：把每条改写成带前缀的文本
	body := "import json,sys\n" +
		"rows=[json.loads(l) for l in open(sys.argv[1])]\n" +
		"open(sys.argv[2],'w').write(''.join(json.dumps({'id':r['id'],'out':'REFINED '+r['payload'][-40:]},ensure_ascii=False)+'\\n' for r in rows))\n"
	if err := writeFile(script, body); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.AddNote(store.Note{Project: "demo", Kind: "convention", State: "pending",
		Text: "改写前：webapp 必须 GOWORK=off"})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	if out, err := runCLI(t, "model", "set", "llm_cmd", "python3 "+script+" {in} {out}", "--db", dbPath); err != nil {
		t.Fatalf("set: %v\n%s", err, out)
	}
	// base 档：不跑
	out, err := runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain(base): %v\n%s", err, out)
	}
	if strings.Contains(out, "笔记改写") {
		t.Fatalf("base 档不该跑改写：\n%s", out)
	}
	// pro + 开启：跑
	t.Setenv("MNEMO_TIER", "pro")
	if out, err := runCLI(t, "model", "on", "note-refine", "--db", dbPath); err != nil {
		t.Fatalf("model on: %v\n%s", err, out)
	}
	out, err = runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain(pro): %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记改写") {
		t.Fatalf("pro 档开启后应自动改写：\n%s", out)
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	notes, err := db.ListNotes("demo", "", "pending", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || !strings.HasPrefix(notes[0].Text, "REFINED") {
		t.Fatalf("笔记应被改写且仍为 pending：%+v", notes)
	}
	_ = id
	t.Setenv("MNEMO_TIER", "")
}

func writeFile(path, body string) error {
	return os.WriteFile(path, []byte(body), 0o644)
}

// TestConfigDumpIsStableContract config dump 是给未来可视化界面的**数据契约**：
// 一次调用给出档位、能力清单（开关/可用性/缺的配置）、各层数据量、保鲜状态。
//
// GUI 不该解析 CLI 文本、也不该自己拼十几个命令 —— 所以这里把关键字段钉住：
// snapshot_version 变了才算 breaking，其余字段只增不改。
func TestConfigDumpIsStableContract(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "config", "dump", "--db", dbPath)
	if err != nil {
		t.Fatalf("config dump: %v\n%s", err, out)
	}
	var snap struct {
		SnapshotVersion int            `json:"snapshot_version"`
		Tier            string         `json:"tier"`
		Schema          int            `json:"schema"`
		Counts          map[string]int `json:"counts"`
		Capabilities    []struct {
			Key        string   `json:"key"`
			Enabled    bool     `json:"enabled"`
			Available  bool     `json:"available"`
			NeedsModel bool     `json:"needs_model"`
			Missing    []string `json:"missing"`
		} `json:"capabilities"`
		Config []struct {
			Key    string `json:"key"`
			Secret bool   `json:"secret"`
		} `json:"config"`
		Maintenance struct {
			Enabled   bool   `json:"enabled"`
			IntervalS int64  `json:"interval_s"`
			Status    string `json:"status"`
		} `json:"maintenance"`
	}
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatalf("快照不是合法 JSON：%v\n%s", err, out)
	}
	if snap.SnapshotVersion != 1 {
		t.Fatalf("snapshot_version 应为 1，得到 %d", snap.SnapshotVersion)
	}
	if snap.Tier != "base" || snap.Schema == 0 {
		t.Fatalf("档位/schema 不对：%+v", snap)
	}
	for _, k := range []string{"sessions", "events", "notes", "pages", "docs"} {
		if _, ok := snap.Counts[k]; !ok {
			t.Fatalf("counts 缺字段 %q：%v", k, snap.Counts)
		}
	}
	if len(snap.Capabilities) == 0 {
		t.Fatal("能力清单不该为空（GUI 首页要显示）")
	}
	// base 档下需要模型的能力必须 available=false，且要告诉 GUI 缺什么配置
	for _, c := range snap.Capabilities {
		if c.NeedsModel && c.Available {
			t.Fatalf("base 档不该有可用的模型能力：%+v", c)
		}
	}
	// embed_key_env 必须标 secret，GUI 才知道不能回显值
	var sawSecret bool
	for _, f := range snap.Config {
		if f.Key == "embed_key_env" && f.Secret {
			sawSecret = true
		}
	}
	if !sawSecret {
		t.Fatal("embed_key_env 应标 secret=true（GUI 不回显）")
	}
	if snap.Maintenance.IntervalS == 0 || snap.Maintenance.Status == "" {
		t.Fatalf("保鲜状态缺失：%+v", snap.Maintenance)
	}
}

// TestContaminateSentinel 污染哨兵：会话逐字含 ≥2 条问题就要报出来，已在排除表里的不报。
//
// 为什么钉这条：排除表是手工的。一次"0.86 > 0.71"的假反转，
// 根因就是新出现的开发会话把出题脚本写进了正文 —— 没有哨兵时只能靠人发现数字不对。
func TestContaminateSentinel(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 两个够长的问题（哨兵只认 ≥8 字，避免"构建/端口"这种到处都有的短词）
	q1 := "换监听号那次我改的是哪个文件"
	q2 := "整个 agent 目录想挪到别的机器又不带密钥"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s-dev','pi','pi','/tmp/p',1,'开发会话',1), ('s-ok','pi','pi','/tmp/p',2,'答案会话',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		// 出题会话：两条问题原句都在（python 生成 golden 的脚本回显）
		{SessionID: "s-dev", TurnIdx: 1, TS: 1, Role: "assistant", Kind: "turn",
			Text: "cands=[" + q1 + "， " + q2 + "]\n"},
		{SessionID: "s-ok", TurnIdx: 1, TS: 2, Role: "user", Kind: "turn", Text: q1 + " 那次改的是 config.ts"},
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	set := filepath.Join(t.TempDir(), "q.jsonl")
	body := `{"q":"` + q1 + `","kind":"paraphrase","expect_session":"s-ok"}` + "\n" +
		`{"q":"` + q2 + `","kind":"paraphrase","expect_session":"s-ok"}` + "\n"
	if err := os.WriteFile(set, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	excl := filepath.Join(t.TempDir(), "excl.txt")
	if err := os.WriteFile(excl, []byte("# 空\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "bench", "contaminate", "--db", dbPath, "--set", set, "--exclude-file", excl)
	if err != nil {
		t.Fatalf("contaminate: %v\n%s", err, out)
	}
	if !strings.Contains(out, "s-dev") {
		t.Fatalf("应报出出题会话 s-dev：\n%s", out)
	}
	if strings.Contains(out, "s-ok") {
		t.Fatalf("只含 1 条问题的答案会话不该被报：\n%s", out)
	}
	// 加进排除表后不再报（否则每周都在刷同一条）
	if err := os.WriteFile(excl, []byte("s-dev\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "bench", "contaminate", "--db", dbPath, "--set", set, "--exclude-file", excl)
	if err != nil {
		t.Fatalf("contaminate2: %v\n%s", err, out)
	}
	if strings.Contains(out, "s-dev") {
		t.Fatalf("已排除的会话不该再报：\n%s", out)
	}
}

// TestModelTestCoversEveryOfflineCap 探活必须覆盖每一个 model-offline 能力。
//
// 为什么守：`model test <cap>` 曾经漏了 deep-rerank（它是能力表里第一个 ModelOffline），
// 于是"配了假批处理也能一路通过探活"—— 2026-11-28 真库上就是这么留下一个
// 谎报成功的 /tmp 假脚本的（bench-tuning §95）。漏一个能力 = 漏一条这种路。
func TestModelTestCoversEveryOfflineCap(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	// 遍历 ProCaps 而不是 ModelOffline：`mcp-remember` 是"零模型但只在 pro"的写路径，
	// 它同样要有探活（以前靠 Kind=ModelOffline 混进这个循环，现在靠 Gate）。
	for _, c := range tier.ProCaps() {
		out, err := runCLI(t, "model", "test", c.Key, "--db", dbPath)
		// 没配 llm_cmd 时应该报"还没配离线批处理命令"，而不是"不需要模型"
		if err != nil && strings.Contains(err.Error(), "不需要模型") {
			t.Fatalf("%s 是 pro 能力，探活却报「不需要模型」（switch 漏了这个 key）", c.Key)
		}
		if strings.Contains(out, "不需要模型") {
			t.Fatalf("%s 探活输出错误：%s", c.Key, out)
		}
	}
}

// TestModelLsMarksWritePaths 没有开关的能力（写路径）不能显示成 `[关]`。
//
// 为什么钉：`[关]` 让人去敲 `mnemo model on mcp-remember`，而那条路径根本不读这个开关 ——
// 正是本仓反复要防的"死键"（校准日志说改了、行为一动不动）。
func TestModelLsMarksWritePaths(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "model", "ls", "--db", dbPath)
	if err != nil {
		t.Fatalf("model ls: %v\n%s", err, out)
	}
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "mcp-remember") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("model ls 里应有 mcp-remember：\n%s", out)
	}
	if strings.Contains(line, "[关]") {
		t.Fatalf("写路径不该显示成 [关]（会让人去敲 model on）：%q", line)
	}
	if !strings.Contains(line, "[—]") {
		t.Fatalf("写路径应显示 [—]：%q", line)
	}
	if !strings.Contains(out, "写路径：没有开关与配置") {
		t.Fatalf("应说明写路径没有开关：\n%s", out)
	}
}

// TestCapSwitchIsWired 三处"只查档位"的入口必须真的看开关。
//
// 2026-12-04 之前 `page-llm` / `rel-extract` / `note-contradict` 的入口只过 requireTierFor，
// 不查 modelcfg.Enabled —— `mnemo model off page-llm` 敲完照跑，而 `model ls` 显示 [关]。
// 这类"旋钮不接线"比没有旋钮更坏：人以为自己关掉了。
func TestCapSwitchIsWired(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		cap  string
		args []string
	}{
		{"page-llm", []string{"page", "build", "--writer", "llm", "--db", dbPath}},
		{"note-contradict", []string{"note", "links", "--judge", "--db", dbPath}},
	} {
		if err := modelcfg.SetEnabled(db, tc.cap, false); err != nil {
			t.Fatal(err)
		}
		_, err := runCLI(t, tc.args...)
		if err == nil || !strings.Contains(err.Error(), "没开") {
			t.Fatalf("%s 关了还跑：err=%v", tc.cap, err)
		}
		// 开了之后必须过闸（下一步报的是"没素材/两段式"，不再是"没开"）
		if err := modelcfg.SetEnabled(db, tc.cap, true); err != nil {
			t.Fatal(err)
		}
		_, err = runCLI(t, tc.args...)
		if err != nil && strings.Contains(err.Error(), "没开") {
			t.Fatalf("%s 开了还说没开：%v", tc.cap, err)
		}
	}
}

// TestDoctorCapabilityHealth 体检要看得见"能力的四要素互相矛盾"。
//
// 三种矛盾各一条：开关开着但档位不允许（死键的另一半）、开着但没通道、档位允许且数据在但开关关着。
// 这三条以前都要靠人踩：`cap_digest=1` 却没配 llm_cmd，`doctor` 一句不吭。
func TestDoctorCapabilityHealth(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_LLM_CMD", "")

	// ① 开着但没通道
	if err := modelcfg.SetEnabled(db, "digest", true); err != nil {
		t.Fatal(err)
	}
	out, derr := runCLI(t, "doctor", "--db", dbPath)
	if derr == nil {
		t.Fatalf("doctor 有告警应非零退出：\n%s", out)
	}
	if !strings.Contains(out, "digest 开着，但没有可用通道") {
		t.Fatalf("开着却没通道应报出来：\n%s", out)
	}

	// ② 开着但档位不允许（把库切回 base）
	if err := db.MetaSet("tier", "base"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_TIER", "")
	out, derr = runCLI(t, "doctor", "--db", dbPath)
	if derr == nil {
		t.Fatalf("doctor 有告警应非零退出：\n%s", out)
	}
	if !strings.Contains(out, "digest 开着，但当前档位（base）下它一次都不会跑") {
		t.Fatalf("开关开着却被档位挡着，应报出来：\n%s", out)
	}

	// ③ 档位允许、数据都在、只差一个开关：文档段向量（造一行向量数据）
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_DOC_VECTOR", "")
	if err := modelcfg.SetEnabled(db, "doc-vector", false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO docs(root, rel, lang, bytes, mtime, updated_at) VALUES ('/tmp','x.md','zh',10,1,1)`); err != nil {
		t.Fatalf("造文档：%v", err)
	}
	// 文档段向量：embeddings 里有一行 doc 段就算"数据在"（DocVectorCoverage 就是这么数的）
	if _, err := db.W().Exec(`INSERT INTO doc_chunks(doc_id, line_from, line_to, text, text_bigram, heading, text_rel, built_at)
		VALUES (1, 1, 1, '沙箱', '沙箱', '', '', 1)`); err != nil {
		t.Fatalf("造文档段：%v", err)
	}
	if _, err := db.W().Exec(`INSERT INTO embeddings(chunk_kind, chunk_id, model, dim, vec)
		VALUES ('doc', 1, 'm', 4, x'00000000')`); err != nil {
		t.Fatalf("造文档段向量：%v", err)
	}
	out, derr = runCLI(t, "doctor", "--db", dbPath)
	if derr == nil {
		t.Fatalf("doctor 有告警应非零退出：\n%s", out)
	}
	if !strings.Contains(out, "doc-vector 关着，但它产出的数据都在") {
		t.Fatalf("数据在而开关关着，应提示只差一个开关：\n%s", out)
	}
}
