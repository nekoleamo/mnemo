package redact

import (
	"strings"
	"testing"
)

// ghTokenFixture 形似 GitHub PAT 的**假** token（运行期拼，文件里不留字面量）。
func ghTokenFixture() string {
	return "ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789"
}

// TestApplyMasksKnownCredentials 各家 key 的字面前缀必须被打码，且保留前后几位便于认。
func TestApplyMasksKnownCredentials(t *testing.T) {
	cases := []struct {
		name, in, wantContains, wantNotContains string
	}{
		{"openai", `OPENAI_API_KEY=sk-proj-abcdefghijklmnopqrstuvwx`, "sk-p…uvwx", "abcdefghijklmnopqrstuvwx"},
		{"anthropic", `export ANTHROPIC=sk-ant-api03-abcdefghijklmnop`, "…mnop", "api03-abcdefghijklmnop"},
		// GitHub PAT 的夹具在运行期拼：`ghp_` + 36 位正好是真实 token 的形态，
		// 写成字面量会被 GitHub 的 secret scanning / push protection 当成真 key 拦下来。
		{"github", "token " + ghTokenFixture(), "ghp_", "0123456789"},
		{"aws", `aws_access_key_id = AKIAIOSFODNN7EXAMPLE`, "AKIA", "IOSFODNN7EXAMPLE"},
		{"slack", `xoxb-123456789012-abcdefghijkl`, "xoxb", "123456789012-abcdefghijkl"},
		{"jwt", `Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U`, "eyJh", "dozjgNryP4J3jVmNHl0w5N"},
		{"bearer", `curl -H "Authorization: Bearer abcdefghijklmnopqrstuvwxyz"`, "Bearer ", "abcdefghijklmnopqrstuvwxyz"},
		{"url", `postgres://user:s3cr3tpassword@db.internal:5432/x`, "://user:***@", "s3cr3tpassword"},
		{"assignment", `api_key = "1234567890abcdef1234"`, "api_key", "1234567890abcdef1234"},
		{"pem", "-----BEGIN RSA PRIVATE KEY-----\nMIIEow…\n-----END RSA PRIVATE KEY-----", "已打码", "MIIEow"},
	}
	for _, c := range cases {
		out, n := Apply(c.in)
		if n == 0 {
			t.Errorf("%s：应该命中，实际没命中：%q", c.name, c.in)
			continue
		}
		if !strings.Contains(out, c.wantContains) {
			t.Errorf("%s：打码后应保留辨认线索 %q，实际 %q", c.name, c.wantContains, out)
		}
		if strings.Contains(out, c.wantNotContains) {
			t.Errorf("%s：明文没打掉：%q", c.name, out)
		}
	}
}

// TestApplyLeavesCorpusAlone 过度打码 = 毁语料。这些常见形状**不许**动：
// 路径、UUID、时间戳、中文正常句子、代码里的变量名、哈希。
func TestApplyLeavesCorpusAlone(t *testing.T) {
	keep := []string{
		"沙箱里跑构建脚本总失败，看看 ~/.pi/agent/tools/sandbox.sh",
		"commit 4b46713 feat(sources): 通用 NDJSON adapter",
		"会话 01a00000-0000-0000-0000-000000000000 排在第一名",
		"tokens_est = 0 · abstract_written 0",
		"func main() { log.Fatal(store.Open(path)) }",
		"sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"SELECT * FROM sessions WHERE id = ?1",
		"1.5 倍——这是数学符号，不是密码",
		"password := os.Getenv(\"MNEMO_KEY\")",
	}
	for _, s := range keep {
		if out, n := Apply(s); n != 0 || out != s {
			t.Errorf("不该动这段文本（命中 %d 条）：\n  原：%s\n  后：%s", n, s, out)
		}
	}
}

// TestApplyIdempotentMarkerPatterns PEM 与 URL 口令这两种"整段/分组替换"最容易写成不收敛：
// 替换产物长得还像原模式，第二次扫又会命中，scan → apply 永远清不完。
func TestApplyIdempotentMarkerPatterns(t *testing.T) {
	for _, in := range []string{
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----",
		"postgres://user:s3cr3tpassword@db.internal:5432/x",
	} {
		once, n1 := Apply(in)
		twice, n2 := Apply(once)
		if n1 == 0 || n2 != 0 || once != twice {
			t.Fatalf("不幂等：%q\n once=%q (n=%d)\ntwice=%q (n=%d)", in, once, n1, twice, n2)
		}
	}
}

// TestApplyIdempotent 打码必须幂等：事件去重靠归一化文本的 hash，
// 不确定/不可重复的打码会在重复索引时造出重复事件。
func TestApplyIdempotent(t *testing.T) {
	in := `key=sk-proj-abcdefghijklmnopqrstuvwx and ` + ghTokenFixture()[:33]
	once, n1 := Apply(in)
	twice, n2 := Apply(once)
	if n1 == 0 {
		t.Fatal("第一次就该命中")
	}
	if n2 != 0 || once != twice {
		t.Fatalf("打码不幂等：n2=%d\n once=%q\ntwice=%q", n2, once, twice)
	}
}

// TestCount 只数不改。
func TestCount(t *testing.T) {
	s := "sk-proj-abcdefghijklmnopqrstuvwx + AKIAIOSFODNN7EXAMPLE"
	if n := Count(s); n != 2 {
		t.Fatalf("应数到 2 条，实际 %d", n)
	}
	if strings.Count(s, "sk-proj-") != 1 {
		t.Fatal("Count 不该改原串")
	}
}
