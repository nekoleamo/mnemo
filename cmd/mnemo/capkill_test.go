package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// TestCapKillReasonNotAttributedToBase 被能力总开关 `MNEMO_CAP_<KEY>=0` 关掉的能力，
// 提示里必须指明开关名、且不能说成「base 档不调模型」——用户照 base 档提示切 pro 也是一场空
// （2026-12-30 审查 · 同类 cap-kill-misattributed-to-base）。
//
// 钉四处用户/模型可见输出：llmBlocked、`mnemo index` 的向量刷新行、refineVM 的改写面板原因、
// 以及 tier.KillReason 自身的「未关掉时返回空串」边界。
func TestCapKillReasonNotAttributedToBase(t *testing.T) {
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if got := tier.KillReason("note-refine"); got != "" {
		t.Fatalf("没关总开关时 tier.KillReason 应返回空串，得到 %q", got)
	}

	// ① 没关总开关：仍按档位报错（base 档提示保持原样）
	t.Setenv("MNEMO_TIER", "")
	if got := llmBlocked(db, "note-refine"); got != "base 档不调模型（先 mnemo init --tier pro）" {
		t.Fatalf("base 档该报 base 档提示：%q", got)
	}
	// ② 关掉总开关：指明开关，不得再提 base 档
	t.Setenv("MNEMO_CAP_NOTE_REFINE", "0")
	got := llmBlocked(db, "note-refine")
	if !strings.Contains(got, "MNEMO_CAP_NOTE_REFINE") {
		t.Fatalf("被总开关关掉应指明开关名：%q", got)
	}
	if strings.Contains(got, "base 档") {
		t.Fatalf("被总开关关掉不该归因 base 档：%q", got)
	}

	// ③ refineVM 同一口径：被总开关关掉的面板原因不能写「当前是 base 档」
	s := &uiServer{db: db, token: "t"}
	vm := s.refineVM(1, 0)
	if vm.Available {
		t.Fatal("note-refine 被总开关关掉时改写面板不该可用")
	}
	if !strings.Contains(vm.Reason, "MNEMO_CAP_NOTE_REFINE") || strings.Contains(vm.Reason, "base 档") {
		t.Fatalf("refineVM 应说清是总开关关掉的：%q", vm.Reason)
	}
	t.Setenv("MNEMO_CAP_NOTE_REFINE", "")
	if vm := s.refineVM(1, 0); !strings.Contains(vm.Reason, "base 档") {
		t.Fatalf("没关总开关时 refineVM 仍该报 base 档：%q", vm.Reason)
	}

	// ④ `mnemo index` 的派生层刷新（refreshDerivedLayers）：被总开关关掉时不能打印「属于 pro 档能力」
	t.Setenv("MNEMO_CAP_VECTOR_BUILD", "0")
	c := indexCmd()
	var buf bytes.Buffer
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SetContext(context.Background())
	refreshDerivedLayers(c, db)
	out := buf.String()
	if !strings.Contains(out, "向量刷新未启用：vector-build 被 MNEMO_CAP_VECTOR_BUILD 关闭") {
		t.Fatalf("index 应说清是总开关关掉的：\n%s", out)
	}
	if strings.Contains(out, "向量刷新属于 pro 档能力") {
		t.Fatalf("被总开关关掉时不该归因 pro/base 档：\n%s", out)
	}
	// 没关总开关（base 档）：仍按档位提示
	t.Setenv("MNEMO_CAP_VECTOR_BUILD", "")
	buf.Reset()
	refreshDerivedLayers(c, db)
	if !strings.Contains(buf.String(), "向量刷新属于 pro 档能力（base 不调任何模型），已跳过") {
		t.Fatalf("base 档应保留原提示：\n%s", buf.String())
	}
}

// TestDoctorCapKillNotMisattributedToBase 被能力总开关 `MNEMO_CAP_<KEY>=0` 关掉的能力
// 不能被归因成「base 档」：那样用户切到 pro 也是一场空（2026-12-30 审查）。
//
// 钉三处用户可见输出：derivedGapCheck 的会话向量行、checkEmbedLayer 的 embedding 行、
// checkRerankLayer 的重排行。
func TestDoctorCapKillNotMisattributedToBase(t *testing.T) {
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	dbPath, _ := fixtureDB(t)
	// 先切 pro 档（带假 embedding 探活服务）：被总开关关掉后必须仍说「被总开关关掉」，
	// 而不是退回「base 档不调模型」。
	db := openTestDB(t, dbPath)
	setProVectorTier(t, db, "Qwen3-Embedding-0.6B")
	db.Close()

	t.Setenv("MNEMO_CAP_VECTOR_EMBED", "0")
	t.Setenv("MNEMO_CAP_RERANK_LOCAL", "0")
	t.Setenv("MNEMO_RERANK_REMOTE", "")
	t.Setenv("MNEMO_RERANK_URL", "http://127.0.0.1:9")
	out, _ := runCLI(t, "doctor", "--db", dbPath)
	for _, want := range []string{
		"会话向量 未启用：vector-embed 被 MNEMO_CAP_VECTOR_EMBED 关闭：切到 pro 档也不会生效",
		"· vector-embed 被 MNEMO_CAP_VECTOR_EMBED 关闭：切到 pro 档也不会生效",
		"rerank-local 被 MNEMO_CAP_RERANK_LOCAL 关闭：切到 pro 档也不会生效",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("被总开关关掉时应指明开关（不能归因 base 档），缺 %q：\n%s", want, out)
		}
	}
	for _, bad := range []string{
		"会话向量 未启用（base 档不调模型",
		"但档位是 base：重排通道不生效",
	} {
		if strings.Contains(out, bad) {
			t.Fatalf("能力是被总开关关掉的，不该归因 base 档 %q：\n%s", bad, out)
		}
	}
}
