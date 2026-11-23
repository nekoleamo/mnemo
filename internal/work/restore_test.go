package work

import (
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestRestoreSpans 还原"被替换的原文"：两种 harness 风格、path 后缀匹配、
// 非编辑参数（shell 命令里正好带这个路径）要跳过、最新在前。
func TestRestoreSpans(t *testing.T) {
	db := newDB(t)

	// pi 风格：edits[] 两段（同一次编辑按原顺序）
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 1, TS: 100, Role: "assistant", Kind: "tool_call",
		ToolName: "edit", Path: "/tmp/demo/main.go",
		Text: `{"path":"/tmp/demo/main.go","edits":[{"oldText":"旧的一行","newText":"新的一行"},{"oldText":"旧的二行","newText":"新的二行"}]}`})
	// claude 风格：old_string/new_string
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 2, TS: 200, Role: "assistant", Kind: "tool_call",
		ToolName: "Edit", Path: "/tmp/demo/main.go",
		Text: `{"file_path":"/tmp/demo/main.go","old_string":"claude 的旧串","new_string":"claude 的新串"}`})
	// 不是编辑参数（同一个 path 出现在 shell 命令里）
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 3, TS: 300, Role: "assistant", Kind: "tool_call",
		ToolName: "bash", Path: "/tmp/demo/main.go",
		Text: `{"command":"go build ./tmp/demo/main.go"}`})
	// 别的文件：不该出现
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 4, TS: 400, Role: "assistant", Kind: "tool_call",
		ToolName: "edit", Path: "/tmp/demo/other.go",
		Text: `{"path":"/tmp/demo/other.go","edits":[{"oldText":"别的文件","newText":"x"}]}`})

	// 绝对路径
	spans, err := RestoreSpans(db, "/tmp/demo/main.go", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(spans) != 3 {
		t.Fatalf("应有 3 段（2 pi + 1 claude），实际 %d: %+v", len(spans), spans)
	}
	// 最新在前
	if spans[0].TS != 200 || spans[0].OldText != "claude 的旧串" {
		t.Fatalf("最新一条应是 claude 风格：%+v", spans[0])
	}
	// 同一次编辑的两段保持原顺序
	if spans[1].OldText != "旧的一行" || spans[2].OldText != "旧的二行" {
		t.Fatalf("同一次编辑的段落顺序错了：%+v", spans[1:])
	}

	// 相对路径：按 "/"+path 后缀匹配
	spans2, err := RestoreSpans(db, "demo/main.go", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(spans2) != 3 {
		t.Fatalf("相对路径应同样命中 3 段，实际 %d", len(spans2))
	}

	// limit 只影响列表
	if got, _ := RestoreSpans(db, "/tmp/demo/main.go", 2); len(got) != 2 {
		t.Fatalf("limit 应截到 2 条，实际 %d", len(got))
	}

	// 不存在的文件：空结果 + 不报错
	if got, err := RestoreSpans(db, "no/such.go", 0); err != nil || len(got) != 0 {
		t.Fatalf("不存在的文件应返回空: %v %v", got, err)
	}
	// 空 path：报错（不能把整库的编辑都列出来）
	if _, err := RestoreSpans(db, "  ", 0); err == nil {
		t.Fatal("空 path 应报错")
	}
}

// TestRestoreSpansReadsExternalized 超 2 KB 的编辑参数在 event_blobs 里，必须能读回全文。
func TestRestoreSpansReadsExternalized(t *testing.T) {
	db := newDB(t)
	big := strings.Repeat("被替换的很长的一行\n", 400) // > 2 KB → 外置
	text := `{"path":"/tmp/demo/big.go","edits":[{"oldText":` + quoteJSON(big) + `,"newText":"x"}]}`
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 1, TS: 100, Role: "assistant", Kind: "tool_call",
		ToolName: "edit", Path: "/tmp/demo/big.go", Text: text})

	spans, err := RestoreSpans(db, "/tmp/demo/big.go", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(spans) != 1 {
		t.Fatalf("应有 1 段，实际 %d", len(spans))
	}
	if !spans[0].Truncated {
		t.Fatal("超长正文应标成外置")
	}
	if len(spans[0].OldText) != len(big) {
		t.Fatalf("外置正文没读全：%d != %d", len(spans[0].OldText), len(big))
	}
}

// quoteJSON 把字符串转成 JSON 字符串字面量（测试里手拼参数用）。
func quoteJSON(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
