package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestDocVectorBaseTierRejected base 档必须拒绝 `vector build --kind doc`，而且**在连网之前**拒绝。
//
// 为什么这条单独写（tier_test.go 已经遍历了全部 model 能力）：那条只证明"登记过了"，
// 这条证明**命令真的走了那道闸**。区别很大：登记了但命令忘了 requireTierFor，
// 遍历用例照样绿，而用户会在 base 档上看见自己的文本被发去 embedding 服务。
func TestDocVectorBaseTierRejected(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	// 故意指向一个不存在的地址：如果闸门失效，报错会是"连不上"而不是"需要模型"
	out, err := runCLI(t, "vector", "build", "--kind", "doc", "--db", dbPath,
		"--url", "http://127.0.0.1:1", "--model", "fake")
	if err == nil {
		t.Fatalf("base 档应当拒绝建文档向量，实际成功：\n%s", out)
	}
	if !strings.Contains(err.Error(), "需要模型") || !strings.Contains(err.Error(), "--tier pro") {
		t.Fatalf("拦截信息要说明为什么并要求 pro 档，得到：%v", err)
	}
	if strings.Contains(err.Error(), "embedding 服务不可用") {
		t.Fatalf("闸门失效了：先去连了服务再报错（%v）", err)
	}
}

// TestDocFindBaseTierSkipsVector base 档的 `doc find` 不许调 embedding，且要报 why=tier。
//
// base 的承诺是"零模型"：一个隐形的向量调用会让这句承诺变成假的，而用户完全看不出来
// （慢 50 ms 只会被当成"这台机器就这样"）。所以这里同时断言**输出里看得见**。
func TestDocFindBaseTierSkipsVector(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "guide.md"),
		[]byte("# 沙箱\n\n构建一律走 tools/sandbox.sh，不要直跑宿主。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "doc", "index", dir, "--db", dbPath); err != nil {
		t.Fatalf("doc index: %v\n%s", err, out)
	}
	// 把 embedding 目标指向不存在的端口：一旦走进向量路就会 why=error，不会是 tier
	t.Setenv("MNEMO_EMBED_URL", "http://127.0.0.1:1")
	t.Setenv("MNEMO_EMBED_MODEL", "fake")
	out, err := runCLI(t, "doc", "find", "沙箱构建", "--db", dbPath, "--format", "json")
	if err != nil {
		t.Fatalf("doc find: %v\n%s", err, out)
	}
	var resp struct {
		Vector string `json:"vector"`
		Why    string `json:"why"`
		Hits   []struct {
			Rel string `json:"rel"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("--format json 的输出不是预期对象：%v\n%s", err, out)
	}
	if resp.Why != "tier" {
		t.Fatalf("base 档应当报 why=tier，得到 %q（%s）", resp.Why, out)
	}
	if len(resp.Hits) == 0 {
		t.Fatalf("FTS 结果照常要有，实际 0 条：%s", out)
	}
}

// TestIncrementalDocVectorsBaseTierNoop maintain 里的文档向量增量在 base 档必须零动作。
//
// 为什么不只测命令闸门：maintain 是**后台**跑的（inject 顺手起），它偷偷调一次模型
// 用户永远看不见 —— base 档的"零模型"承诺就死在这条路径上。返回 0 且不报错（不阻断维护）。
func TestIncrementalDocVectorsBaseTierNoop(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "guide.md"),
		[]byte("# 沙箱\n\n构建一律走 tools/sandbox.sh。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "doc", "index", dir, "--db", dbPath); err != nil {
		t.Fatalf("doc index: %v\n%s", err, out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 把 embedding 目标指向不存在的端口：一旦真去建向量，错误会冒出来
	t.Setenv("MNEMO_EMBED_URL", "http://127.0.0.1:1")
	t.Setenv("MNEMO_EMBED_MODEL", "fake")
	n, err := incrementalDocVectors(t.Context(), db, 40)
	if err != nil {
		t.Fatalf("base 档应当静默跳过，得到错误：%v", err)
	}
	if n != 0 {
		t.Fatalf("base 档不该建任何文档向量，得到 %d 个文件", n)
	}
}
