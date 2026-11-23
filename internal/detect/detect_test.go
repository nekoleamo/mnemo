package detect

import (
	"os"
	"path/filepath"
	"testing"
)

// 这组测试守的是"源探测错 = 索引错目录"：探测结果直接决定 init/index 去哪个目录收会话，
// 探测错了就是"库里 0 会话、召回永远空"，而用户只会以为是坏installation。

// TestKnownUsesSpecs 内置清单必须能解析出至少一个 harness，且字段齐全。
func TestKnownUsesSpecs(t *testing.T) {
	known := Known()
	if len(known) == 0 {
		t.Fatal("内置清单为空（adapters/sources 的 yaml 没加载到？）")
	}
	for _, h := range known {
		if h.ID == "" || h.Label == "" || h.Kind == "" {
			t.Fatalf("harness 字段不全：%+v", h)
		}
		if !Supported(h.ID) {
			t.Fatalf("%s 来自清单却 Supported=false", h.ID)
		}
		if got := Label(h.ID); got != h.Label {
			t.Fatalf("Label(%s)=%q，期望 %q", h.ID, got, h.Label)
		}
	}
}

// TestExistingOnlyRealDirs 目录不存在就不该出现在结果里。
//
// 为什么重要：登记一个不存在的根 = doctor 里一条永远修不好的"源停更"，
// 比不登记更糟（会让人以为装坏了）。
func TestExistingOnlyRealDirs(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	// pi 源的环境变量优先于 yaml 默认值
	t.Setenv("MNEMO_PI_ROOT", real)
	t.Setenv("MNEMO_CLAUDE_ROOT", filepath.Join(dir, "没有这个目录"))

	var gotPI bool
	for _, h := range Existing() {
		if h.ID == "pi" {
			gotPI = true
			if h.Root != real {
				t.Fatalf("pi 的根应是环境变量指定的 %s，得到 %s", real, h.Root)
			}
		}
		if h.ID == "claude" {
			t.Fatal("不存在的目录不该出现在 Existing()")
		}
	}
	if !gotPI {
		t.Fatalf("存在的目录应被探测到：%v", Existing())
	}

	// 指到一个普通文件而不是目录 → 也不算
	file := filepath.Join(dir, "afile")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_PI_ROOT", file)
	for _, h := range Existing() {
		if h.ID == "pi" {
			t.Fatal("普通文件不该被当成会话根目录")
		}
	}
}

// TestSupportedAndEnvName 未知源不能装成"支持"（会静默收不到任何会话）。
func TestSupportedAndEnvName(t *testing.T) {
	if Supported("nope-not-a-source") {
		t.Fatal("未知源不该被支持")
	}
	if Label("nope-not-a-source") != "nope-not-a-source" {
		t.Fatal("未知源的 Label 应原样返回")
	}
	if EnvName("nope-not-a-source") != "" {
		t.Fatal("未知源不该有环境变量名")
	}
	if EnvName("pi") == "" {
		t.Fatal("pi 应有根目录环境变量名（提示用户时要用）")
	}
}
