package work

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestWriteBackPiShape 重建的 transcript 必须满足 pi 的加载契约（实测三条硬要求）：
// content 是**分片数组**（字符串会炸 "content.flatMap is not a function"）、
// assistant 必须带 usage（缺了报 "Cannot read properties of undefined (reading 'totalTokens')"）、
// message.timestamp 是毫秒数（ISO 是行级 timestamp 的事）。
func TestWriteBackPiShape(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`UPDATE sessions SET harness='pi', cwd='/tmp/demo' WHERE id='s1'`); err != nil {
		t.Fatal(err)
	}
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 0, TS: 1000, Role: "user", Kind: "turn", Text: "第一个问题"})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 1, TS: 2000, Role: "assistant", Kind: "turn", Text: "第一个回答"})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 2, TS: 3000, Role: "tool", Kind: "tool_result", Text: "工具输出（不写回）"})

	body, stats, err := WriteBackPi(db, "s1")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 3 {
		t.Fatalf("应有 session + 2 条消息（tool 结果跳过），实际 %d 行：\n%s", len(lines), body)
	}
	if stats.Messages != 2 || stats.Skipped != 1 {
		t.Fatalf("统计不对：%+v", stats)
	}

	var head map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &head); err != nil {
		t.Fatal(err)
	}
	if head["type"] != "session" || head["cwd"] != "/tmp/demo" || head["id"] != "s1" {
		t.Fatalf("session 行不对：%v", head)
	}

	prev := ""
	for i, line := range lines[1:] {
		var row struct {
			Type     string `json:"type"`
			ID       string `json:"id"`
			ParentID string `json:"parentId"`
			Msg      struct {
				Role      string           `json:"role"`
				Content   []map[string]any `json:"content"`
				Timestamp int64            `json:"timestamp"`
				Usage     map[string]any   `json:"usage"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("第 %d 行不是合法 JSON: %v", i+2, err)
		}
		if row.Type != "message" || row.ParentID != prev {
			t.Fatalf("parentId 链断了：%+v（期望父 %q）", row, prev)
		}
		if len(row.Msg.Content) != 1 || row.Msg.Content[0]["type"] != "text" {
			t.Fatalf("content 必须是 [{type:text,text:…}] 分片数组：%+v", row.Msg.Content)
		}
		if row.Msg.Timestamp == 0 {
			t.Fatal("message.timestamp 必须是毫秒数")
		}
		if row.Msg.Role == "assistant" && row.Msg.Usage["totalTokens"] == nil {
			t.Fatal("assistant 必须带 usage.totalTokens（pi 会读它）")
		}
		if row.Msg.Role == "user" && row.Msg.Usage != nil {
			t.Fatal("user 不该带 usage")
		}
		prev = row.ID
	}
}

// TestWriteBackPiRejectsOtherHarness 非 pi 会话明确报错（不要写一个坏文件）。
func TestWriteBackPiRejectsOtherHarness(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`UPDATE sessions SET harness='claude' WHERE id='s1'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := WriteBackPi(db, "s1"); err == nil {
		t.Fatal("非 pi 会话应报错")
	}
	if _, _, err := WriteBackPi(db, "不存在"); err == nil {
		t.Fatal("不存在的会话应报错")
	}
}

// TestPiSessionPath bucket 规则必须与 pi 的真实目录名一致（否则写回去也找不到）。
func TestPiSessionPath(t *testing.T) {
	got := PiSessionPath("/root", "/Users/x/Documents/Working/mnemo", "01abc", time.Date(2026, 11, 26, 2, 27, 55, 0, time.UTC).UnixMilli())
	want := "/root/--Users-x-Documents-Working-mnemo--/2026-11-26T02-27-55-000Z_01abc.jsonl"
	if got != want {
		t.Fatalf("路径 = %q，期望 %q", got, want)
	}
}
