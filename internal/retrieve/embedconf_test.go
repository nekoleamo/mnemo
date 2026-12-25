package retrieve

import (
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestResolveEmbedPrecedence pro 档的 embedding 本地/线上都行，取值优先级
// **环境变量 > 库里的配置**；没有内置默认目标；key 只从环境变量读、绝不入库。
func TestResolveEmbedPrecedence(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 什么都没配 = 空（2026-11-28 把“作者本机 18201”这个默认值删了：
	// 在别人的机器上它就是“pro 档开着、向量路每轮静默失败”）
	for _, k := range []string{"MNEMO_EMBED_URL", "MNEMO_EMBED_MODEL", "MNEMO_EMBED_KEY_ENV", "MNEMO_EMBED_KEY",
		"MY_EMBED_KEY", "OTHER_KEY"} {
		t.Setenv(k, "")
	}
	cfg := ResolveEmbed(db)
	if cfg.Configured() {
		t.Fatalf("没配就不该有可用目标: %+v", cfg)
	}
	if cfg.URL != "" || cfg.Model != "" || cfg.URLFrom != "未配置" || cfg.ModelFrom != "未配置" {
		t.Fatalf("未配置时的字段不对: %+v", cfg)
	}
	// KeyEnv 默认回退分支：没配 embed_key_env / MNEMO_EMBED_KEY_ENV 时用 MNEMO_EMBED_KEY，key 为空
	if cfg.KeyEnv != "MNEMO_EMBED_KEY" || cfg.Key != "" {
		t.Fatalf("未配置时 KeyEnv 应回退默认 MNEMO_EMBED_KEY 且 key 为空: %+v", cfg)
	}

	// 库里配了线上服务：跟着走
	for k, v := range map[string]string{
		"embed_url":     "https://embed.example.com/v1",
		"embed_model":   "Qwen3-Embedding-4B",
		"embed_key_env": "MY_EMBED_KEY",
	} {
		if _, err := db.W().Exec(`INSERT INTO meta(key,value) VALUES(?1,?2)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			t.Fatal(err)
		}
	}
	cfg = ResolveEmbed(db)
	if cfg.URL != "https://embed.example.com/v1" || cfg.Model != "Qwen3-Embedding-4B" || cfg.URLFrom != "db" {
		t.Fatalf("库里的配置没生效: %+v", cfg)
	}
	if !cfg.Remote() {
		t.Fatal("线上地址应判成 Remote")
	}
	if cfg.KeyEnv != "MY_EMBED_KEY" {
		t.Fatalf("key 环境变量名应从库里读: %q", cfg.KeyEnv)
	}
	if cfg.Key != "" {
		t.Fatal("库里不该有 key，也不该从库里读出来")
	}

	// MNEMO_EMBED_KEY_ENV 覆盖库里的 embed_key_env（与 modelcfg.Get 同源）
	t.Setenv("MNEMO_EMBED_KEY_ENV", "OTHER_KEY")
	t.Setenv("OTHER_KEY", "sk-other")
	cfg = ResolveEmbed(db)
	if cfg.KeyEnv != "OTHER_KEY" || cfg.Key != "sk-other" {
		t.Fatalf("MNEMO_EMBED_KEY_ENV 应覆盖 embed_key_env: %+v", cfg)
	}
	t.Setenv("MNEMO_EMBED_KEY_ENV", "")
	t.Setenv("OTHER_KEY", "")

	// 环境变量优先（临时切服务 / CI 里指到桩服务）
	t.Setenv("MNEMO_EMBED_URL", "http://127.0.0.1:9999")
	t.Setenv("MNEMO_EMBED_MODEL", "桩模型")
	t.Setenv("MY_EMBED_KEY", "sk-test")
	cfg = ResolveEmbed(db)
	if cfg.URL != "http://127.0.0.1:9999" || cfg.Model != "桩模型" || cfg.URLFrom != "env" {
		t.Fatalf("环境变量应优先: %+v", cfg)
	}
	if cfg.Key != "sk-test" {
		t.Fatalf("key 应从 embed_key_env 指定的环境变量读: %q", cfg.Key)
	}
	if cfg.Remote() {
		t.Fatal("127.0.0.1 不该判成线上")
	}
}

// TestEmbedRemoteDetection 回环地址（含端口、含路径）都算本地；别的主机一律线上。
func TestEmbedRemoteDetection(t *testing.T) {
	for _, c := range []struct {
		url   string
		local bool
	}{
		{"http://127.0.0.1:18201", true},
		{"http://127.0.0.1:18201/v1", true},
		{"http://localhost:18201", true},
		{"https://embed.example.com/v1", false},
		{"http://10.0.0.5:8080", false},
	} {
		got := !EmbedConfig{URL: c.url}.Remote()
		if got != c.local {
			t.Fatalf("%s: local=%v，期望 %v", c.url, got, c.local)
		}
	}
}
