package main

import "testing"

// TestIsProcessReceipt 过程回执的边界：拦"这次干到哪了"，不拦"现在定成了什么"。
//
// 为什么钉（2026-12-07）：免费通道 20 个会话里大半抽出的是 subject「CLI 审查范围」这类，
// 格式全对、回写全过 —— 提示词明令禁止也没用，只能在回写侧零模型再拦一道。
func TestIsProcessReceipt(t *testing.T) {
	cases := []struct {
		subject, claim string
		want           bool
	}{
		{"CLI 审查范围", "CLI 审查范围限定为本次改动路径", true},
		{"本次改动", "已提交 a0445a8", true},
		{"测试状态", "全绿", true},
		{"当前版本", "v0.5.3", true},
		{"下一步", "把 facts 覆盖抬到 55%", true},
		// 真状态不该被拦
		{"沙箱策略", "沙箱执行一律走 tools/sandbox.sh，不直跑宿主", false},
		{"成本口径", "成本按所选模型的窗口 ×80% 算压缩线", false},
		{"已迁移到", "记忆层从 legacycli 迁到 mnemo", false},
		{"主模型", "走 api-relay，provider 必须显式 thinkingFormat: deepseek", false},
	}
	for _, c := range cases {
		if got := isProcessReceipt(c.subject, c.claim); got != c.want {
			t.Fatalf("isProcessReceipt(%q, %q) = %v，期望 %v", c.subject, c.claim, got, c.want)
		}
	}
}
