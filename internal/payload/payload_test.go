package payload

import "testing"

// TestLooks 每类 payload 一条正例 + 一条"别误伤"的反例。
//
// 为什么反例更重要：误判（把散文当 JSON）会让召回把可读片段换掉、抽取把好结论丢掉，
// 而这类 bug 在数字上表现为"召回变差"，根本查不到根因。
func TestLooks(t *testing.T) {
	cases := []struct {
		text string
		want Kind
		why  string
	}{
		// 正例
		{`{"command":"cd /tmp && ls","timeout":900}`, JSON, "工具调用 JSON"},
		{`[{"value":"all","label":"整个 provider"}]`, JSON, "JSON 数组"},
		{"{\"a\":1}\n{\"b\":2}\n{\"c\":3}\n", JSONL, "JSONL 流"},
		{"<?xml version=\"1.0\"?><a>1</a>", XML, "XML 声明"},
		{"<div class=\"x\">hi</div>", XML, "HTML"},
		{"diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b", Diff, "unified diff"},
		{"aGVsbG8gd29ybGQgdGhpcyBpcyBhIGxvbmcgYmFzZTY0IHBheWxvYWQgZm9yIHRlc3RpbmcgcHVycG9zZXNoZWxsbyB3b3JsZCB0aGlzIGlzIGEgbG9uZyBiYXNlNjQgcGF5bG9hZCBmb3IgdGVzdGluZyBwdXJwb3Nlcw==", Base64, "长 base64"},
		{"name,age,city\n张三,30,北京\n李四,25,上海\n王五,40,广州", CSV, "CSV 四行"},
		{"a\tb\tc\nd\te\tf\ng\th\ti", CSV, "TSV"},
		{"name: mnemo\nversion: 1\npath: /tmp\n", YAML, "YAML 多键"},
		{"cd /home/dev/repo && go test ./... 2>/dev/null | head", Code, "命令行特征"},
		{"func (d *DB) Close() error { return d.w.Close() }", Code, "代码符号密度"},
		{"binary\x00data", Binary, "含 NUL"},

		// 反例（散文/中文/普通文本都不该被判成结构化）
		{"沙箱里跑构建脚本总失败，原因是 pnpm 找不到 workspace", None, "中文散文"},
		{"The retry loop never resets the counter, so the worker kept a stale lease.", None, "英文散文"},
		{"结论：把笔记权重从 0.25 提到 0.4，因为 0.25 下它排到 30 名之外。", None, "带标点的中文结论"},
		{"", None, "空串"},
		// JS 对象字面量：不是合法 JSON，但确实是代码（符号密度高）
		{"{a: 1}", Code, "JS 对象字面量"},
		{"< 这个符号在散文里也常见", None, "单独的 < 不算 XML"},
		{"短串abc", None, "短文本不算 base64"},
	}
	for _, c := range cases {
		if got := Looks(c.text); got != c.want {
			t.Fatalf("%s：Looks(%q) = %q，期望 %q", c.why, trunc(c.text), got, c.want)
		}
	}
}

// TestIsStructured 快捷判据与 Looks 一致。
func TestIsStructured(t *testing.T) {
	if IsStructured("普通中文正文") {
		t.Fatal("散文不该被判成结构化")
	}
	if !IsStructured(`{"a":1}`) {
		t.Fatal("JSON 应判成结构化")
	}
}

// TestShort 日志摘要（None 时也要给出可读信息）。
func TestShort(t *testing.T) {
	if got := Short(None, "abcd"); got != "text: 4 B" {
		t.Fatalf("Short(None) = %q", got)
	}
	if got := Short(JSON, "{}"); got != "json: 2 B" {
		t.Fatalf("Short(JSON) = %q", got)
	}
}

func trunc(s string) string {
	if len([]rune(s)) > 30 {
		return string([]rune(s)[:30]) + "…"
	}
	return s
}
