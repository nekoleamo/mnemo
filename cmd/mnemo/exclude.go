package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
)

// evalExcludes 评测时要排除的会话（出题会话本身）。
//
// 为什么需要：评测集是在真实会话里生成的 —— 出题那段 python 脚本原样落在会话正文里，
// 于是"哪个会话逐字提到这个查询"第一名永远是**出题那个会话**，而不是答案所在会话。
// 实测（2026-11-24）：7 题里 mnemo 有 4 题的第一名是出题会话，评委看到的是脚本
// 与调试日志，直接判 0 —— 排名没错，**分母被污染了**。
//
// 记录方式：`bench/golden/exclude-sessions.txt`，一行一个会话 id（支持 8 位前缀、
// # 注释、空行）。文件不存在就是空表（不影响没有污染的题集）。
//
// 2026-12-10：这个函数以前 open 失败直接 return nil —— 换个 cwd 就是 19 条排除
// 全静默失效（默认值是**相对路径**），分数被逐字抢答压低却看不出原因。
// 现在拆成两半：显式给了路径却读不到 → 返回 error，由 bench 家族打 ⚠（退出码仍 0）；
// 路径为空 = “本来就不排”（recall/inject 的默认），继续静默。
func loadExcludes(path string) ([]string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.IndexAny(line, " \t"); i > 0 {
			line = line[:i]
		}
		out = append(out, strings.ToLower(line))
	}
	return out, sc.Err()
}

// evalExcludes 静默版（非 bench 家族用：排不排都不影响结论的那些路径）。
func evalExcludes(path string) []string {
	out, _ := loadExcludes(path)
	return out
}

// warnExcludeMissing 统一的「排除表读不到」告警：只说事实与后果，不 exit 非 0。
//
// 为什么只 ⚠ 不退：后台评测走 spawnSelf，输出只进 ~/.mnemo/trend/bench-auto.log，
// 非 0 退出会把 maintain/UI 的自动评测从“能跑”变成“失败”；⚠ 行本就在
// autoBenchReport 的 quiet 白名单里，不会丢证据。
func warnExcludeMissing(w io.Writer, path string, err error) {
	fmt.Fprintf(w, "⚠ exclude 表读不到（%s：%v）：本轮不含任何排除，成绩不可归因（不在仓库根跑就是这条；用 --exclude-file 指绝对路径）\n", path, err)
}

// hitExcluded 判断**一行文本**里是否出现被排除的会话 id。
//
// 坑：早期版本这里写的是 HasPrefix(行, 前缀) —— 那是给"传入的就是会话 id"用的；
// 传整行时（"1. [pi] Working/mnemo · … · 01a0000b-…"）永远不命中，于是排除表哑掉。
// 分成两个函数：idExcluded（前缀，用于 id）与 hitExcluded（包含，用于文本行）。
func hitExcluded(line string, excludes []string) bool {
	s := strings.ToLower(line)
	for _, e := range excludes {
		if e != "" && strings.Contains(s, e) {
			return true
		}
	}
	return false
}
