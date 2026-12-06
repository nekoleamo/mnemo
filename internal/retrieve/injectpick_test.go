package retrieve

import (
	"context"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// substrEmbedder 按"文本里出现的关键词"返回固定向量（不连服务）。
// 用于验证取段的排序真的走余弦，而不是名次/时间。
type substrEmbedder struct {
	rules []struct {
		sub string
		vec []float32
	}
	def []float32
}

func (e *substrEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = e.def
		for _, r := range e.rules {
			if strings.Contains(t, r.sub) {
				out[i] = r.vec
				break
			}
		}
	}
	return out, nil
}

// TestInjectPickChoosesAnswerEvent 取段的排序必须是"贴着问题的那条事件"胜，
// 不是"最新那条"也不是"最长那条"。
//
// 为什么值得一条用例：这条路的收益（25 条答不了的块能不能救）离线量不出大数
// （见 bench-tuning §147.2 的负结果：依据句 6/19 可回答、整块净 +1/−2），所以唯一的护卫就是"机制本身没走偏" ——
// 一旦有人把排序改成 recency，数字上看不出差别，行为已经全错。
func TestInjectPickChoosesAnswerEvent(t *testing.T) {
	db := newDB(t)
	// 新建一条自己的会话（不动 seed 里的 s0~s4：它们在别的用例里被当基准）
	sid := "s-pick"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES (?, 'pi','pi','/tmp/p',1,'取舍',3)`, sid); err != nil {
		t.Fatal(err)
	}
	add := func(ts int64, text string) {
		t.Helper()
		if _, err := db.InsertEvents([]store.EventRow{{SessionID: sid, TurnIdx: int(ts), TS: ts, Role: "assistant", Kind: "turn", Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	// 三条事件：一条像答案（与问题同向），一条噪声（反向），一条工具 JSON（形状门该丢掉）
	add(1, "先跑了一遍 lint，又看了一下文档和测试输出，整理了一堆无关的细节，最后也没有什么结论，先放着吧，等下次再说。")
	add(2, "结论：把回滚脚本改成先备份再删，旧的快照留 7 天，删之前先跑一次演练，确认能从备份恢复出来再动真库；顺带把回滚也写成一条命令，免得下次手忙脚乱按错目录。备份目录放在 home 下的 backups 里，每次跑完打印一行保存在哪，方便人复核。")
	add(3, `{"command":"go test ./...","timeout":600}`)

	t.Setenv("MNEMO_EMBED_MODEL", "test-model")
	emb := &substrEmbedder{
		rules: []struct {
			sub string
			vec []float32
		}{
			{"回滚", []float32{1, 0}},    // 答案句
			{"先跑了一遍", []float32{0, 1}}, // 噪声句
		},
		def: []float32{0, 1},
	}
	r := New(db)
	r.SetEmbedder(emb)
	q := "回滚脚本该怎么改"

	// 默认关：一个字节都不补（也不发 embedding）
	if got := r.InjectPick(context.Background(), q, []Hit{{SessionID: sid}}); got != nil {
		t.Fatalf("默认关时不该补任何东西: %v", got)
	}

	t.Setenv("MNEMO_INJECT_PICK", "1")
	got := r.InjectPick(context.Background(), q, []Hit{{SessionID: sid}})
	if len(got[sid]) == 0 {
		t.Fatal("开了取段却什么都没挑到")
	}
	if !strings.Contains(got[sid], "回滚脚本改成先备份") {
		t.Fatalf("挑错了事件：%q", got[sid])
	}
	if strings.Contains(got[sid], "先跑了一遍") {
		t.Fatalf("挑到了噪声事件：%q", got[sid])
	}
}

// TestPickSentencePicksOverlappingSentence 事件里挑句按词面重叠，且绝不返回表格断头句。
func TestPickSentencePicksOverlappingSentence(t *testing.T) {
	text := "第一句讲的是别的事情，跟问题无关。\n第二句：回滚脚本要改成先备份再删旧的快照。\n第三句又是别的。"
	got := pickSentence(text, "回滚脚本怎么改")
	if !strings.Contains(got, "回滚脚本要改成先备份") {
		t.Fatalf("没挑到最贴问题的那句：%q", got)
	}
	if strings.Contains(got, "\n") {
		t.Fatalf("摘句不该跨行：%q", got)
	}
}
