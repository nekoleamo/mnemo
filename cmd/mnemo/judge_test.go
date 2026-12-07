package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeJudge 造一个假判官脚本：只留 1 条不回，其余按 payload 里有没有 "YES" 判。
// 用文件而不是内联命令：modelcfg.Run 走 strings.Fields，带空格的命令拼不出来。
func writeJudge(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "judge.sh")
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestJudgeInjectRows 语义判官的契约：只判有 expect_facts 的条目、漏回的不计入分母、
// 批处理非零退出但写出了结果文件时仍然继续（429/超时是常态）。
func TestJudgeInjectRows(t *testing.T) {
	judge := writeJudge(t, `#!/bin/sh
in="$1"; out="$2"
python3 - "$in" "$out" <<'PY'
import json,sys
src,dst=sys.argv[1],sys.argv[2]
rows=[json.loads(l) for l in open(src) if l.strip()]
with open(dst,'w') as f:
    for r in rows:
        if r["i"] == 2:      # 故意漏一条：模拟 429
            continue
        hit = "记忆块里确实有" in r["payload"]
        f.write(json.dumps({"i":r["i"],"ok":True,"out":"YES" if hit else "NO"})+"\n")
sys.exit(1)                  # 批处理有失败条目时不返回 0
PY
`)
	rows := []injectRow{
		{Q: "q0", Facts: []string{"A"}, Got: "记忆块里确实有 A 的内容"},
		{Q: "q1", Facts: []string{"B"}, Got: "完全无关"},
		{Q: "q2", Facts: []string{"C"}, Got: "记忆块里确实有 C 的内容"}, // 判官漏回
		{Q: "q3", Got: "没有 expect_facts 的条目"},                 // 不该进分母
	}
	yes, n, skipped, err := judgeInjectRows(rows, judge+" {in} {out}")
	if err != nil {
		t.Fatalf("判官非零退出但有结果文件时不该报错：%v", err)
	}
	if yes != 1 || n != 2 || skipped != 1 {
		t.Fatalf("判官口径不对：yes=%d n=%d skipped=%d（应为 1/2/1）", yes, n, skipped)
	}
}

// TestJudgeInjectRowsFailsLoudly 判官没写出结果文件时必须报错，不能静默记 0。
//
// 为什么钉：静默 0 会把"判官没跑"写成"语义命中率 0%"，比不报还坏（2026-12-07 的教训）。
func TestJudgeInjectRowsFailsLoudly(t *testing.T) {
	judge := writeJudge(t, "#!/bin/sh\nexit 3\n")
	_, _, _, err := judgeInjectRows([]injectRow{{Q: "q", Facts: []string{"A"}, Got: "x"}}, judge+" {in} {out}")
	if err == nil || !strings.Contains(err.Error(), "判官没写出结果") {
		t.Fatalf("应报「判官没写出结果」，实际 %v", err)
	}
}

// TestJudgeVerdict 判官不老实时的三层解析（2026-12-07：百炼 qwen3.8-flash 会在前面加解释）。
func TestJudgeVerdict(t *testing.T) {
	cases := []struct {
		out string
		hit bool
		ok  bool
	}{
		{"YES", true, true},
		{"no", false, true},
		{"YES\n因为记忆块里明确写了这条结论", true, true},
		{"根据提供的记忆块，**判官通道确实在跑**。\n记录明确指出该通道正在运行，并且能稳定返回 `YES`。", true, true},
		{"根据提供的记忆块，**判官通道确实在跑**。", false, false}, // 既没标记也没判断词 = 没答
		{"**结论：不匹配（无关）**", false, true},
		{"经过比对，两者没有关系", false, true},
		{"嗯……这个不好说", false, false},
		{"", false, false},
	}
	for _, c := range cases {
		hit, ok := judgeVerdict(c.out)
		if hit != c.hit || ok != c.ok {
			t.Fatalf("judgeVerdict(%q) = (%v,%v)，期望 (%v,%v)", c.out, hit, ok, c.hit, c.ok)
		}
	}
}
