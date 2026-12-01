package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCountCollectable 采集自查的文件计数口径。
//
// 为什么要分三类（本机实测踩到的）：Claude Code 把 spawned agent 的转录写成
// `agent-<id>.jsonl`，内容常常只有一条 "Warmup"；而空闲会话的主转录可以是 **0 字节**。
// 把它们都算成"可采集文件"，自查就会给出"部分入库（会话 2 / 文件 8）"这种误导结论。
func TestCountCollectable(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("aaa.jsonl", `{"type":"session"}`+"\n")
	write("bbb.jsonl", "")
	write("agent-1.jsonl", `{"isSidechain":true}`+"\n")
	write("agent-2.jsonl", `{"isSidechain":true}`+"\n")
	write("note.md", "不是 jsonl")

	c := countCollectable(dir, ".jsonl")
	if c.main != 1 || c.side != 2 {
		t.Fatalf("应为主 1 / 子代理 2（空文件与 .md 不计），得到 main=%d side=%d", c.main, c.side)
	}
	if got := countCollectable(filepath.Join(dir, "没有这个目录"), ".jsonl"); got.main != 0 {
		t.Fatalf("不存在的目录应为 0，得到 %d", got.main)
	}
}

// TestCheckVerdict 结论口径：只有"目录有文件但库里没有"才算硬缺口。
func TestCheckVerdict(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name       string
		fc         fileCount
		registered bool
		sessions   int64
		want       string
		nextHas    string
	}{
		{"不存在", fileCount{}, false, 0, "没有这个目录", ""},
		{"空目录", fileCount{}, false, 0, "空目录", ""},
		{"登记了但是空", fileCount{}, true, 2, "空目录（已登记", ""},
		{"有文件没登记", fileCount{main: 3}, false, 0, "有文件但没登记", "mnemo init"},
		{"登记了没索引", fileCount{main: 3}, true, 0, "有文件没入库", "有文件没入库"},
		{"部分入库", fileCount{main: 8}, true, 2, "部分入库", "index"},
		{"在用", fileCount{main: 3}, true, 5, "在用", ""},
	}
	for _, c := range cases {
		root := dir
		if c.name == "不存在" {
			root = filepath.Join(dir, "没有这个目录")
		}
		state, next := checkVerdict(root, c.fc, c.registered, c.sessions)
		if !strings.Contains(state, c.want) {
			t.Fatalf("%s：结论应为 %q，得到 %q", c.name, c.want, state)
		}
		if c.nextHas != "" && !strings.Contains(next, c.nextHas) && !strings.Contains(state, c.nextHas) {
			t.Fatalf("%s：下一步应包含 %q，得到 %q / %q", c.name, c.nextHas, state, next)
		}
	}
	if got, _ := checkVerdict(filepath.Join(dir, "没有这个目录"), fileCount{}, false, 0); got != "没有这个目录" {
		t.Fatalf("目录不存在应报“没有这个目录”，得到 %q", got)
	}
}
