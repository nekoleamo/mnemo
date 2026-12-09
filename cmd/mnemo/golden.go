package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// 人工评测集的读取（`bench/golden/queries.jsonl` 那类"自带真值"的行）。
//
// 这里只有"结构 + 读文件"两件事：写行格式的是 `bench needles`（自动造集）与人工整理，
// 读它的是 `calibrate`（扫参）与 `bench eval`。之所以单独一个文件：
// 它被多处共用，放进任何一个命令文件都会变成"为了一个类型引一整条命令链"。

// goldenQuery 一行人工评测数据。
type goldenQuery struct {
	Q      string `json:"q"`
	Kind   string `json:"kind"`
	Expect string `json:"expect_session"`
	// ExpectSessions 多证据集的真值（一个问题的答案散在多个会话里）。
	// ⚠ 污染哨兵的真值保护必须也看这个字段 —— 只看 expect_session 会让"多证据集的真值"
	// 被当成出题会话塞进排除表（2026-12-01 实测踩到：01a00047 / 01a0007d 既是某题的 expect_session，
	// 又是另一题的 evidence，只按单真值判断就会误删）。
	ExpectSessions []string `json:"expect_sessions,omitempty"`
	// Verdict 人工判过的那次结论（命中/部分/未命中），只有早期基线行才有。
	Verdict string `json:"verdict,omitempty"`
	// LabelIssue 这条查询的真值本身有问题（实测：期望会话里根本没有查询词，
	// 原来是靠文件路径/时间捞到的）。标了之后不进判决分母，但仍会跑、仍会打印。
	LabelIssue bool `json:"label_issue,omitempty"`
}

// readGolden 读一份 JSONL 评测集（一行一条；空行与 `#` 注释行跳过）。
//
// `#` 注释合法是为了让每套集的顶部能写“这套集量什么、现值多少、旧读数为什么作废”
// （doc-30 / ent-20 / reflect-12 都有）。以前注释会让解析直接报 invalid character '#'，
// 结果是集里每加一段说明就少一个能跑的工具（`bench eval` / `verify` / `contaminate`）。
func readGolden(path string) ([]goldenQuery, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []goldenQuery
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var g goldenQuery
		if err := json.Unmarshal([]byte(line), &g); err != nil {
			return nil, fmt.Errorf("解析 %s: %w", path, err)
		}
		out = append(out, g)
	}
	return out, sc.Err()
}

// truncRunes 截到 n 个字符（按 rune 算，超了加省略号；中文/emoji 不会被切成半个字）。
func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
