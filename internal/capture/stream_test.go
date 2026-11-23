package capture

import (
	"os"
	"path/filepath"
	"testing"
)

// TestStreamFromOffset 增量契约：从偏移续读只返回新增行，游标随内容推进，
// 且"下次该从哪读"必须等于文件大小（不然增量会重复解析或漏行）。
func TestStreamFromOffset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")
	content := "line1\nline2\nline3\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	var got []string
	cur, read, err := Stream(path, 0, func(line []byte) error {
		got = append(got, string(line))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "line1" || got[2] != "line3" {
		t.Fatalf("首次解析不对: %v", got)
	}
	if read != int64(len(content)) {
		t.Fatalf("读字节 = %d, 期望 %d", read, len(content))
	}
	if cur.Offset != cur.Size || cur.Size != int64(len(content)) {
		t.Fatalf("游标不对: %+v", cur)
	}

	// 追加一行后再续读：只回新增那行
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("line4\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	got = nil
	cur2, read2, err := Stream(path, cur.Offset, func(line []byte) error {
		got = append(got, string(line))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "line4" {
		t.Fatalf("续读应只有新增行, 得到 %v", got)
	}
	if read2 != int64(len("line4\n")) || cur2.Size != int64(len(content)+len("line4\n")) {
		t.Fatalf("续读字节=%d size=%d", read2, cur2.Size)
	}

	// 文件没变 → Fresh 返回 false（适配器据此整文件跳过）
	fs, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if Fresh(path, fs, cur2) {
		t.Fatal("文件未变时不该判为需要解析")
	}
	// 内容变了（size 不同）→ 需要解析
	if !Fresh(path, fs, FileCursor{Offset: 0, Size: 1}) {
		t.Fatal("size 不符时应判为需要解析")
	}
}

// TestStreamHandlesCRLFAndNoTrailingNewline 真实日志里两种都有：
// 行尾 \r\n 要剥掉，最后一个没有换行符的行也要算一行（否则增量会一直等下一行）。
func TestStreamHandlesCRLFAndNoTrailingNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.jsonl")
	if err := os.WriteFile(path, []byte("a\r\nb"), 0o644); err != nil {
		t.Fatal(err)
	}
	var got []string
	if _, _, err := Stream(path, 0, func(line []byte) error {
		got = append(got, string(line))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("CRLF/无换行尾处理不对: %q", got)
	}
}

// TestStreamFailurePropagates 回调报错必须原样返回（适配器靠它把坏行计进 BadLines）。
func TestStreamFailurePropagates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	if err := os.WriteFile(path, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := Stream(path, 0, func([]byte) error { return os.ErrInvalid })
	if err == nil {
		t.Fatal("回调错误应传播出来")
	}
	if _, _, err := Stream(filepath.Join(t.TempDir(), "missing.jsonl"), 0, func([]byte) error { return nil }); err == nil {
		t.Fatal("文件不存在应报错")
	}
}

// TestFirstLineAndTrimEOL 会话元信息永远取第 0 行（增量续读会错过它）。
func TestFirstLineAndTrimEOL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"session"}`+"\r\n第二行\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	line, err := FirstLine(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(line) != `{"type":"session"}` {
		t.Fatalf("第 0 行 = %q", line)
	}
	if got := string(TrimEOL([]byte("abc\r\n\r\n"))); got != "abc" {
		t.Fatalf("TrimEOL = %q", got)
	}
	if got := string(TrimEOL(nil)); got != "" {
		t.Fatalf("TrimEOL(nil) = %q", got)
	}
}

// TestCursorEnsure 游标从空值起步时不能是 nil map（适配器直接写 c.Files[...]）。
func TestCursorEnsure(t *testing.T) {
	var c Cursor
	c.Ensure()
	if c.Files == nil {
		t.Fatal("Ensure 之后 Files 不能是 nil")
	}
	c.Files["/x"] = FileCursor{Offset: 1, Size: 1}
	c.Ensure() // 幂等：不能把已有的 map 清掉
	if len(c.Files) != 1 {
		t.Fatalf("Ensure 把已有游标清掉了: %v", c.Files)
	}
}
