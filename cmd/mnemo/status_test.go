package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCheckWeeklyRun 周任务留痕的三种状态：没留痕（info）/ 上次失败（warn）/ 太久没成功（warn）/ 正常（ok）。
//
// 守的是 2026-12-07 之前那次"双重静默停摆"：plist 没装 + 脚本引用已删文件，trend 几个月没长，
// 而 doctor 一个字都不说。现在每轮写一行 {at, ok, sets, injects, snapshot}，doctor 读最后一行。
func TestCheckWeeklyRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MNEMO_HOME", home)
	dir := filepath.Join(home, "trend")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "weekly.jsonl")
	var buf strings.Builder
	warns := 0
	warn := func(f string, a ...any) { warns++; buf.WriteString("WARN " + fmt.Sprintf(f, a...) + "\n") }
	okf := func(f string, a ...any) { buf.WriteString("OK " + fmt.Sprintf(f, a...) + "\n") }

	// ① 没留痕：info，不算问题
	checkWeeklyRun(&buf, warn, okf)
	if warns != 0 || !strings.Contains(buf.String(), "没有留痕") {
		t.Fatalf("没留痕应只给 info：\n%s", buf.String())
	}

	// ② 上次失败：必须 warn
	writeLine := func(ms int64, okv bool) {
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"at":%d,"ok":%v,"sets":18,"injects":4,"snapshot":"x.db"}`+"\n", ms, okv)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeLine(time.Now().Add(-time.Hour).UnixMilli(), false)
	buf.Reset()
	warns = 0
	checkWeeklyRun(&buf, warn, okf)
	if warns != 1 || !strings.Contains(buf.String(), "失败") {
		t.Fatalf("上次失败应 warn：\n%s", buf.String())
	}

	// ③ 超过 8 天没成功：warn（停摆要能被发现）
	writeLine(time.Now().Add(-9*24*time.Hour).UnixMilli(), true)
	buf.Reset()
	warns = 0
	checkWeeklyRun(&buf, warn, okf)
	if warns != 1 || !strings.Contains(buf.String(), "没成功过") {
		t.Fatalf("太久没成功应 warn：\n%s", buf.String())
	}

	// ④ 正常：ok，且带上"召回/注入套数与快照"
	writeLine(time.Now().Add(-2*time.Hour).UnixMilli(), true)
	buf.Reset()
	warns = 0
	checkWeeklyRun(&buf, warn, okf)
	if warns != 0 || !strings.Contains(buf.String(), "上次成功") || !strings.Contains(buf.String(), "x.db") {
		t.Fatalf("正常时应 ok 且带快照名：\n%s", buf.String())
	}
	_ = path
}
