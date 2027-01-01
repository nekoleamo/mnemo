package sources

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/nekoleamo/mnemo/internal/capture"
)

// writeZstdStream 把 write 产出的解压字节压成 zstd 落到 dir/name，返回路径。
func writeZstdStream(t *testing.T, dir, name string, write func(w *zstd.Encoder)) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw, err := zstd.NewWriter(f)
	if err != nil {
		t.Fatal(err)
	}
	write(zw)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestStreamZstdBoundedLine 超长单行（无换行）必须在读的过程中就被截断（unbounded-line-buffer）：
// 以前 ReadBytes 先把整行读进内存再比 MaxLine，守卫形同虚设。
func TestStreamZstdBoundedLine(t *testing.T) {
	dir := t.TempDir()
	chunk := bytes.Repeat([]byte("a"), 1<<20)
	p := writeZstdStream(t, dir, "bigline.zstd", func(w *zstd.Encoder) {
		for i := 0; i < 33; i++ { // 33 MB > capture.MaxLine(32MB)，且没有换行
			if _, err := w.Write(chunk); err != nil {
				t.Fatal(err)
			}
		}
	})
	_, _, err := streamZstd(p, func([]byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "单行超过") {
		t.Fatalf("超长单行应报「单行超过」：%v", err)
	}
}

// TestStreamZstdTotalCap 解压总字节上限（readbytes-maxline-zstd）：畸形/炸弹文件超 512MB 即断。
func TestStreamZstdTotalCap(t *testing.T) {
	if testing.Short() {
		t.Skip("short：要写 512MB 解压流")
	}
	dir := t.TempDir()
	line := bytes.Repeat([]byte("b"), 1023)
	line = append(line, '\n')
	p := writeZstdStream(t, dir, "bomb.zstd", func(w *zstd.Encoder) {
		for i := 0; i < 513; i++ { // 513 × 1MB
			for j := 0; j < 1024; j++ {
				if _, err := w.Write(line); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	_, _, err := streamZstd(p, func([]byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "解压后超过") {
		t.Fatalf("超总字节上限应报错：%v", err)
	}
}

// TestStreamZstdCursorPreRead 游标尺寸取**读之前**的 stat（cursor-race）：
// 读窗口内追加的字节不能被标成「已验证」——游标 Size 必须是读前尺寸，追加后 Fresh 为真。
func TestStreamZstdCursorPreRead(t *testing.T) {
	dir := t.TempDir()
	p := writeZstdStream(t, dir, "race.zstd", func(w *zstd.Encoder) {
		w.Write([]byte("{\"a\":1}\n"))
	})
	st0, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	appended := false
	cur, _, err := streamZstd(p, func([]byte) error {
		if !appended {
			appended = true
			f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			f.Write([]byte("appended-bytes"))
			f.Close()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cur.Size != st0.Size() || cur.Offset != st0.Size() {
		t.Fatalf("游标应记读前尺寸 %d，实际 %+v（读后 stat 会把窗口内追加标成已验证）", st0.Size(), cur)
	}
	st1, _ := os.Stat(p)
	if !capture.Fresh(p, st1, cur) {
		t.Fatal("文件读后变大了，Fresh 必须为真（下次整份重读）")
	}
}

// TestFirstLineZstdBounded 首行同样受 MaxLine 约束（以前 ReadBytes 无界读首行）。
func TestFirstLineZstdBounded(t *testing.T) {
	dir := t.TempDir()
	chunk := bytes.Repeat([]byte("c"), 1<<20)
	p := writeZstdStream(t, dir, "bigfirst.zstd", func(w *zstd.Encoder) {
		for i := 0; i < 33; i++ {
			if _, err := w.Write(chunk); err != nil {
				t.Fatal(err)
			}
		}
	})
	a := Adapter{Spec: Spec{Compression: "zstd"}}
	if _, err := a.firstLine(p); err == nil || !strings.Contains(err.Error(), "单行超过") {
		t.Fatalf("超长首行应报错：%v", err)
	}
	ok := writeZstdStream(t, dir, "ok.zstd", func(w *zstd.Encoder) {
		w.Write([]byte("{\"x\":1}\nsecond\n"))
	})
	line, err := a.firstLine(ok)
	if err != nil || string(line) != "{\"x\":1}" {
		t.Fatalf("正常首行读取不对：%q err=%v", line, err)
	}
}

// TestDecodeLineRequireCases decodeLine 与 decodeLineRule 对 require_cases 必须同口径：
// case 级 require 命中即整行走该规则（布尔归一化），不命中才落回 key 分派
// （adapter-case-require：以前只有 decodeLineRule 做了这一步，decodeLine 单独调会漏）。
func TestDecodeLineRequireCases(t *testing.T) {
	spec := Spec{
		TS:  []string{"at"},
		Key: []string{"kind"},
		RequireCases: []RequireCase{{
			Require: map[string]string{"flag": "true"},
			Case:    Case{Emit: &Emit{Role: "system", Kind: "summary", Text: []string{"body"}}},
		}},
		Cases: map[string]*Case{
			"say": {Emit: &Emit{Role: "user", Kind: "turn", Text: []string{"body"}}, Turn: true},
		},
	}
	lines := []string{
		`{"kind":"say","flag":true,"at":1789000001000,"body":"摘要正文"}`,
		`{"kind":"say","at":1789000002000,"body":"普通提问"}`,
		`{"kind":"say","flag":false,"at":1789000003000,"body":"假旗标"}`,
	}
	for _, line := range lines {
		tr1, tr2 := 0, 0
		r1, ts1, e1, b1 := spec.decodeLine([]byte(line), "sess", &tr1)
		r2, ts2, e2, b2 := spec.decodeLineRule([]byte(line), "sess", &tr2)
		if ts1 != ts2 || e1 != e2 || b1 != b2 || len(r1) != len(r2) || tr1 != tr2 {
			t.Fatalf("decodeLine 与 decodeLineRule 分叉：line=%s\n  %v/%d/%v/%v/%d vs %v/%d/%v/%v/%d",
				line, r1, ts1, e1, b1, tr1, r2, ts2, e2, b2, tr2)
		}
		for i := range r1 {
			if r1[i] != r2[i] {
				t.Fatalf("行 %d 不一致：%+v vs %+v", i, r1[i], r2[i])
			}
		}
	}
	// 第一行必须走 require_cases（flag=true → summary，不 ++turn）；第三行落回 key 分派（turn）
	tr := 0
	rows, _, _, _ := spec.decodeLine([]byte(lines[0]), "sess", &tr)
	if len(rows) != 1 || rows[0].Kind != "summary" || rows[0].Role != "system" || tr != 0 {
		t.Fatalf("require_cases 命中行未走 summary 规则：%+v turn=%d", rows, tr)
	}
	tr = 0
	rows, _, _, _ = spec.decodeLine([]byte(lines[2]), "sess", &tr)
	if len(rows) != 1 || rows[0].Kind != "turn" || rows[0].Role != "user" || tr != 1 {
		t.Fatalf("require 未命中应落回 key 分派：%+v turn=%d", rows, tr)
	}
}
