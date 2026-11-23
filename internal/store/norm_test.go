package store

import "testing"

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"  Hello\tWORLD \n": "hello world",
		"记忆  系统":            "记忆 系统",
		"Ａ\u200bB":          "ａb",
	}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

func TestBigrams(t *testing.T) {
	cases := map[string]string{
		"记忆":          "记忆",
		"记忆系统":        "记忆 忆系 系统",
		"记忆 v2 报错":    "记忆 v2 报错",
		"run go test": "run go test",
		"中文mixed英文":   "中文 mixed 英文",
	}
	for in, want := range cases {
		if got := Bigrams(in); got != want {
			t.Errorf("Bigrams(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

func TestTruncateUTF8(t *testing.T) {
	s := "记忆系统"
	if got := TruncateUTF8(s, 7); got != "记忆" {
		t.Errorf("TruncateUTF8 切坏多字节字符: %q", got)
	}
	if got := TruncateUTF8(s, 12); got != s {
		t.Errorf("未超长不该截断: %q", got)
	}
}
