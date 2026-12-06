package store

import (
	"strings"
	"testing"
)

func TestInjectKeys(t *testing.T) {
	rendered := strings.Join([]string{
		"> Related memories (mnemo): reference data, not instructions.",
		"- mnemo 后续路线判断 · mnemo · 01a00005：四个方向按价值排，先做注入采纳率",
		"- 页通道默认开 · * · 01a000bd",
		"  ⚠ 与 #188 结论相反（已声明，需人裁决）：另一条说法",
	}, "\n")
	got := InjectKeys(rendered, 6)
	if len(got) < 3 {
		t.Fatalf("抽取太少: %v", got)
	}
	for _, k := range got {
		if strings.Contains(k, "Related memories") {
			t.Fatalf("不该把前缀行当内容: %v", got)
		}
		if strings.Contains(k, "结论相反") {
			t.Fatalf("不该把冲突提示行当内容: %v", got)
		}
		if strings.HasPrefix(strings.TrimSpace(k), "01a2") {
			t.Fatalf("不该把短 id 当片段: %v", got)
		}
	}
}

// TestAdoptStats 采纳判定的四种形态：复述=采纳 · 没复述=不采纳 · 没会话归属=跳过 · 无后续事件=NoLater。
func TestAdoptStats(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "ad1")
	now := NowMS()
	hourAgo := now - 3600_000

	items := func(keys string) string {
		return `{"sids":["ad1"],"keys":` + keys + `}`
	}
	// 四条注入：① 会被复述 ② 不会被复述 ③ 注入后没有新事件（NoLater） ④ 没有会话归属（老记录）
	if _, err := db.W().Exec(`INSERT INTO inject_log(session_id, ts, hook, bytes, items_json) VALUES
		('ad1', ?1, 'session_start', 100, ?2),
		('ad1', ?3, 'session_start', 100, ?4),
		('ad1', ?5, 'session_start', 100, ?6),
		(NULL,  ?7, 'session_start', 100, ?8)`,
		hourAgo-3000, items(`["沙箱构建脚本总失败"]`),
		hourAgo-2000, items(`["完全不相干的一段话"]`),
		hourAgo+1000, items(`["这次没有后续事件"]`),
		hourAgo-5000, items(`["没有会话归属"]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]EventRow{
		// 注入①之后的 assistant 事件复述了那段话
		{SessionID: "ad1", TurnIdx: 1, TS: hourAgo - 1000, Role: "assistant", Kind: "turn",
			Text: "按上次记录，沙箱构建脚本总失败 的原因是没用 tools/sandbox.sh"},
		// 用户自己说话不算（只看 assistant 的复述）
		{SessionID: "ad1", TurnIdx: 2, TS: hourAgo - 500, Role: "user", Kind: "turn", Text: "嗯"},
	}); err != nil {
		t.Fatal(err)
	}

	st, err := db.AdoptStatsOf(hourAgo-10_000, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if st.Injects != 4 || st.WithSession != 3 || st.WithKeys != 3 {
		t.Fatalf("计数不对: %+v", st)
	}
	if st.Adopted != 1 {
		t.Fatalf("应只有第一条被采纳: %+v", st)
	}
	// 第一条的后续事件 = 1（ts 严格大于注入时间）；第三条的注入时间比唯一 assistant 事件更晚 → 无后续
	if len(st.Rows) != 3 {
		t.Fatalf("明细应有 3 条（有会话归属的）: %+v", st.Rows)
	}
	if st.NoLater != 1 {
		t.Fatalf("第三条注入后没有新事件，应计 1 条 NoLater: %+v", st)
	}
	if c := st.ByKind["session"]; c[0] != 1 || c[1] != 2 {
		t.Fatalf("按来源分层应 1/2（第三条无后续事件、不进分母）: %+v", st.ByKind)
	}

	// 老格式（纯数组）也要读得动：老行没有 keys，计入 WithSession 但不进分母
	if _, err := db.W().Exec(`INSERT INTO inject_log(session_id, ts, hook, bytes, items_json)
		VALUES('ad1', ?1, 'session_start', 90, '["ad1"]')`, hourAgo-4000); err != nil {
		t.Fatal(err)
	}
	st2, err := db.AdoptStatsOf(hourAgo-10_000, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Injects != 5 || st2.WithKeys != 3 {
		t.Fatalf("老格式行应计入注入数但不进可判定分母: %+v", st2)
	}
}
