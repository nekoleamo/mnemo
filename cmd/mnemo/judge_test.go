package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeJudge 造一个假判官脚本：只留 1 条不回，其余按 payload 里有没有 "YES" 判。
// 用文件而不是内联命令：modelcfg.Run 走 strings.Fields，带空格的命令拼不出来。
func writeJudge(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		// 造出来的是 #!/bin/sh 脚本，Windows 上跑不了 —— 与 writeFakeLLM 同一条跳过规则
		// （2026-12-08 审查：这三个用例在 Windows 上是失败而不是跳过）。
		t.Skip("假判官是 sh 脚本，Windows 上不适用")
	}
	p := filepath.Join(t.TempDir(), "judge.sh")
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestJudgeInjectRows 语义判官的契约：逐 (行, fact) 判、任一条没回 → 该行 skipped、
// 任一条 YES → 该行 YES；批处理非零退出但写出了结果文件时仍然继续（429/超时是常态）。
func TestJudgeInjectRows(t *testing.T) {
	judge := writeJudge(t, `#!/bin/sh
in="$1"; out="$2"
python3 - "$in" "$out" <<'PY'
import json,sys
src,dst=sys.argv[1],sys.argv[2]
rows=[json.loads(l) for l in open(src) if l.strip()]
with open(dst,'w') as f:
    for r in rows:
        if r["i"] == 3:          # 故意漏一行：模拟 429（整行都不回）
            continue
        p = r["payload"]
        sent = p.split("待查句：",1)[1].split("\n",1)[0] if "待查句：" in p else ""
        block = p.split("记忆块：",1)[1] if "记忆块：" in p else ""
        hit = bool(sent) and sent in block
        f.write(json.dumps({"i":r["i"],"k":r["k"],"ok":True,"out":"YES" if hit else "NO"})+"\n")
sys.exit(1)                      # 批处理有失败条目时不返回 0
PY
`)
	rows := []injectRow{
		// 行 0：两个 fact，第二个命中 → 行 YES
		{Q: "q0", Facts: []string{"A", "B"}, Got: "记忆块里确实有 B 的内容"},
		// 行 1：一条都没命中 → 行 NO
		{Q: "q1", Facts: []string{"C"}, Got: "完全无关"},
		// 行 2：两个 fact，第一个命中 → 行 YES
		{Q: "q2", Facts: []string{"D", "E"}, Got: "记忆块里确实有 D 的内容"},
		// 行 3：判官整行漏回 → 不进分母
		{Q: "q3", Facts: []string{"F"}, Got: "记忆块里确实有 F 的内容"},
		// 行 4：没有 expect_facts → 不进分母
		{Q: "q4", Got: "没有 expect_facts 的条目"},
	}
	yes, n, skipped, sent, err := judgeInjectRows(context.Background(), rows, judge+" {in} {out}")
	if err != nil {
		t.Fatalf("判官非零退出但有结果文件时不该报错：%v", err)
	}
	if yes != 2 || n != 3 || skipped != 1 {
		t.Fatalf("行口径不对：yes=%d n=%d skipped=%d（应为 2/3/1）", yes, n, skipped)
	}
	// 送进判官的条数：q0 两条 + q1 一条 + q2 两条 + q3 一条 = 6（q4 没有 expect_facts，不送）
	if sent != 6 {
		t.Fatalf("送判官条数不对：%d（应为 6）", sent)
	}
	// fact 级诊断：行 0 的第一条 fact 是 NO、第二条是 YES —— 只判 Facts[0] 的实现会算成 NO
	if len(rows[0].FactJudged) != 2 || rows[0].FactJudged[0].Verdict != "no" || rows[0].FactJudged[1].Verdict != "yes" {
		t.Fatalf("逐 fact 诊断不对：%+v", rows[0].FactJudged)
	}
	if rows[2].FactJudged[0].Verdict != "yes" {
		t.Fatalf("行 2 的第一条 fact 应判 YES：%+v", rows[2].FactJudged)
	}
}

// TestJudgeInjectRowsFailsLoudly 判官没写出结果文件时必须报错，不能静默记 0。
//
// 为什么钉：静默 0 会把"判官没跑"写成"语义命中率 0%"，比不报还坏（2026-12-07 的教训）。
func TestJudgeInjectRowsFailsLoudly(t *testing.T) {
	judge := writeJudge(t, "#!/bin/sh\nexit 3\n")
	_, _, _, _, err := judgeInjectRows(context.Background(), []injectRow{{Q: "q", Facts: []string{"A"}, Got: "x"}}, judge+" {in} {out}")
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

// TestJudgeVerdictIgnoresQuotedBlock 兜底找 YES/NO 只看前 200 字符（2026-12-08 审查 D4）。
//
// 判官常把记忆块原文抄回来，块里可能就有 "YES"（"记忆块里的 YES 只是示例，实际不匹配"）——
// 在全文里找会把"没命中"判成命中，错向是**抬高**指标。
func TestJudgeVerdictIgnoresQuotedBlock(t *testing.T) {
	long := "结论：不匹配。\n记忆块原文：… 这里的 YES 只是示例，实际不匹配 …" + strings.Repeat("填充", 200)
	if hit, ok := judgeVerdict(long); ok && hit {
		t.Fatalf("引用块里的 YES 不该被当成命中")
	}
	// 结论在开头就说得清时照常判
	if hit, ok := judgeVerdict("YES —— 记忆块里确实写了这条"); !ok || !hit {
		t.Fatalf("开头明确的 YES 应判命中")
	}
}

// TestJudgeVerdictQuotedBlockAndPolarity 判官把记忆块正文抄回来时，块里的 YES/相关不算结论。
//
// 为什么钉（2026-12-08 审查）：以前"排除引用行"只跳带标记的行，块正文没有标记，原样参与
// 判定 —— 块里写着 YES 或"相关"就会把 NO 翻成 YES（错向是抬高语义命中率）；而否定词整体
// 优先又会把"匹配。块里没有相反的说法"判成 NO。
func TestJudgeVerdictQuotedBlockAndPolarity(t *testing.T) {
	// 结论 NO 在前，回显的块正文里带 YES / 相关：必须判 NO
	quoted := "NO\n记忆块：\n待查句：沙箱脚本\n原文里写着 YES 和 相关，只是示例，勿当真"
	if hit, ok := judgeVerdict(quoted); !ok || hit {
		t.Fatalf("块正文里的 YES/相关不该把结论翻成命中：hit=%v ok=%v", hit, ok)
	}
	// 结论里含否定词、但整体是肯定：「匹配。块里没有相反的说法」
	if hit, ok := judgeVerdict("匹配。记忆块里没有相反的说法"); !ok || !hit {
		t.Fatalf("含否定词但整体肯定时应判命中：hit=%v ok=%v", hit, ok)
	}
	// 同一段里更早的 NO 优先于后面的 YES（以前按列表顺序先查 YES）
	if hit, ok := judgeVerdict("结论 NO，另有 YES 的示例"); !ok || hit {
		t.Fatalf("更早出现的标记说了算（这里应是 NO）：hit=%v ok=%v", hit, ok)
	}
}
