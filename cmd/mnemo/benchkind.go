package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// "kind" 这个词在评测链上指两件完全不同的事，这里放它们的单一出处：
//
//  1. **集格式**（输入）：一套 jsonl 的真值是会话 id 还是会话里的文件路径。
//     它决定走 `bench eval` 还是 `bench doc` —— 两个读取器的结构不兼容，
//     跑错读取器只会得到一个 0 条的空成绩（而命令 exit 0）。
//  2. **成绩行的 kind**（输出）：一处是分类行（path/cmd/释义…），一处是"整套合计"行。
//     文档集的合计行故意叫 `doc` 而不是 `合计`（两层的分数线不同，混进会话口径只会被误读），
//     所以凡是"取合计行"的地方都不能裸比 "合计"。
const (
	benchSetDoc     = "doc"     // 真值是文件（rel），走 bench doc
	benchSetSession = "session" // 真值是会话 id（expect_session / expect_sessions），走 bench eval
)

// benchSetKind 判一套评测集的格式（`bench sweep` 分派用）。
//
// 为什么"看内容"而不是"在清单里打标记"：集是 bench/golden 下自由命名的 jsonl，
// 标记法（`doc:doc-30`）多一种语法，漏标就等于静默跑错读取器；而格式本身只由
// 第一条有效数据决定，读一行就够（两个读取器的第一行结构必然不同）。
// 判不出来时**报错**：猜错的代价是一个 0 条的空成绩，比失败更难发现。
func benchSetKind(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for ln := 1; sc.Scan(); ln++ {
		line := strings.TrimSpace(sc.Text())
		// 空行与 `#` 注释合法（doc-30 / ent-20 / reflect-12 顶部都有说明块）
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var probe struct {
			Rel     string   `json:"rel"`
			Expect  string   `json:"expect_session"`
			Expects []string `json:"expect_sessions"`
		}
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			return "", fmt.Errorf("解析 %s 第 %d 行: %w", path, ln, err)
		}
		switch {
		case strings.TrimSpace(probe.Rel) != "":
			return benchSetDoc, nil
		case strings.TrimSpace(probe.Expect) != "" || len(probe.Expects) > 0:
			return benchSetSession, nil
		}
		return "", fmt.Errorf(`%s 第一条有效行既没有 rel 也没有 expect_session：判不出是文档集还是会话集（文档集 {"rel":…} 用 bench doc，会话集 {"expect_session":…} 用 bench eval）`, path)
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("%s 里没有有效数据行（全是空行/注释）", path)
}

// isTotalKind 一行成绩是不是"这套集 + 这个档位的合计"。
//
// 会话集写 kind='合计'，文档集写 kind='doc'（`bench doc --save` 有意为之）。
// 取合计行的地方一律过这里：漏一处，加进 eval-sets.txt 的 doc-30 就会在
// "下面这些地方"集体失踪 —— 文档表甚至直接拒写（"库里少了 1 套在册集的成绩"）。
func isTotalKind(kind string) bool {
	return kind == "合计" || kind == benchSetDoc
}
