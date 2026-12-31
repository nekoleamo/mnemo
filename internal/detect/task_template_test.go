package detect

import (
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestWorkflowTemplatePrefiltered P3：feedback gaps top3 的 workflow 模板句必须被探针预过滤拦下
// （SkipTaskTemplate），而正常人话提问不能被误拦。
func TestWorkflowTemplatePrefiltered(t *testing.T) {
	templates := []string{
		"严格只输出一个 ```json 对象，包含 verdict 与 findings 两个字段",
		"请只输出 JSON，不要解释",
		"改动：cmd/mnemo/inject.go 判别片段\ngate：wf-gate --only-static → 通过 · 项目 gate → 通过\n待确认：无\n下一轮：LATEST.json 里还剩 2 条没处理",
		"改动：x\ngate：y\n待确认：无\n下一轮：有 3 条",
	}
	for _, s := range templates {
		if got := store.ProbeSkipReason(s); got != store.SkipTaskTemplate {
			t.Fatalf("模板句未被拦或原因码不对：%q → %q（期望 %s）", s, got, store.SkipTaskTemplate)
		}
	}
	// 人话不能被拦（含"下一轮"字样的正常提问必须照常发查询）
	for _, s := range []string{
		"下一轮改什么？",
		"这个 gate 什么时候跑的",
		"把 gate 和待确认两段合并一下",
	} {
		if got := store.ProbeSkipReason(s); got == store.SkipTaskTemplate {
			t.Fatalf("人话被误判成 task_template：%q", s)
		}
	}
}
