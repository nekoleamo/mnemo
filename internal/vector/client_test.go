package vector

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// stubServer 一个 OpenAI 兼容的最小 embedding 服务：对第 i 条输入返回 dim 维向量。
func stubServer(t *testing.T, dim int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req embedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Model == "boom" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"模型没加载"}}`))
			return
		}
		out := embedResponse{}
		for i := range req.Input {
			v := make([]float32, dim)
			for j := range v {
				v[j] = float32(i + j)
			}
			out.Data = append(out.Data, struct {
				Embedding []float32 `json:"embedding"`
				Index     int       `json:"index"`
			}{Embedding: v, Index: i})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
}

func TestEmbedBatch(t *testing.T) {
	srv := stubServer(t, 8)
	defer srv.Close()
	c := New(srv.URL, "test-model", 2*time.Second)
	if c.Model() != "test-model" {
		t.Fatalf("Model() = %q", c.Model())
	}
	vecs, err := c.Embed(context.Background(), []string{"沙箱", "构建"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 2 || len(vecs[0]) != 8 {
		t.Fatalf("向量形状不对: %d 条, 首条 %d 维", len(vecs), len(vecs[0]))
	}
	// 顺序必须与入参一致（第二条的 j=0 分量 = 1）
	if vecs[1][0] != 1 {
		t.Fatalf("返回顺序错位: %v", vecs[1][:2])
	}
	if got, err := c.Embed(context.Background(), nil); err != nil || got != nil {
		t.Fatalf("空入参应直接返回 nil: %v, %v", got, err)
	}
}

func TestEmbedErrors(t *testing.T) {
	srv := stubServer(t, 4)
	defer srv.Close()

	// 服务端 500：错误里要带上面给出的原因，别只说"失败了"
	c := New(srv.URL, "boom", 2*time.Second)
	if _, err := c.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("500 应报错")
	}
	// 连不上：错误里要带地址（排查时第一件事就是确认端口）
	c2 := New("http://127.0.0.1:1", "", 300*time.Millisecond)
	if _, err := c2.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("端口不通应报错")
	}
	// 超时
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer slow.Close()
	c3 := New(slow.URL, "", 50*time.Millisecond)
	if _, err := c3.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("超时应报错")
	}
}

// TestEmbedRejectsWrongCount 服务返回条数不对时必须报错：
// 错位会把 A 会话的向量记到 B 会话名下，比失败更糟。
func TestEmbedRejectsWrongCount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1,2],"index":0}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "", time.Second)
	if _, err := c.Embed(context.Background(), []string{"a", "b"}); err == nil {
		t.Fatal("条数不符应报错")
	}
}

// TestNewNoDefaults 没有内置默认目标：空进空出，由调用方负责报“先配置”。
func TestNewNoDefaults(t *testing.T) {
	c := New("", "", 0)
	if !c.Unconfigured() {
		t.Fatalf("空地址空模型应判为未配置: %#v", c)
	}
	if c.Model() != "" || c.base != "" {
		t.Fatalf("不许再塞默认值: model=%q base=%q", c.Model(), c.base)
	}
	if New("http://x/", "", time.Second).base != "http://x" {
		t.Fatal("末尾斜杠应被去掉")
	}
}

// TestPing Ping 是"派生层自动刷新"那类可跳过路径的前置检查：
// 服务没起必须返回错误（调用方据此安静跳过），服务在就返回 nil。
func TestPing(t *testing.T) {
	// 1) 服务不在
	c := New("http://127.0.0.1:1", "", 200*time.Millisecond)
	if err := c.Ping(context.Background()); err == nil {
		t.Fatal("端口不通时 Ping 必须报错")
	}
	if err := c.Ping(context.Background()); !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("错误里应带上地址（排查第一件事是确认端口）: %v", err)
	}

	// 2) 服务在，但 /v1/models 返回 500（模型没加载完是常见形态）
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c2 := New(srv.URL, "", time.Second)
	if err := c2.Ping(context.Background()); err == nil {
		t.Fatal("500 时 Ping 必须报错")
	} else if !strings.Contains(err.Error(), "500") {
		t.Fatalf("错误里应带上状态码: %v", err)
	}

	// 3) 正常：200 就够（不校验返回体——探活只问"在不在"）
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	defer ok.Close()
	if err := New(ok.URL, "", time.Second).Ping(context.Background()); err != nil {
		t.Fatalf("服务在时 Ping 不该报错: %v", err)
	}

	// 4) 超时算不在
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer slow.Close()
	if err := New(slow.URL, "", 50*time.Millisecond).Ping(context.Background()); err == nil {
		t.Fatal("超时应报错")
	}
}

// TestWithKeySendsBearer 远程 OpenAI 兼容服务要 Bearer；本地 llama.cpp 不需要。
// P3 换模型对比就是靠这个指到线上服务的 Qwen3-Embedding-8B（key 只从环境变量来）。
func TestWithKeySendsBearer(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"embedding":[0.1,0.2],"index":0}]}`)
	}))
	defer srv.Close()

	c := New(srv.URL, "m", time.Second).WithKey("sk-test")
	if _, err := c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer sk-test" {
		t.Fatalf("Authorization = %q", got)
	}
	// 没设 key 时不带：本地服务多一个头无所谓，但"凭空带 token"是不该有的行为
	got = ""
	if _, err := New(srv.URL, "m", time.Second).Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("没有 key 却带了 Authorization: %q", got)
	}
	// Ping 也要能带（派生层自动刷新前先探活）
	got = ""
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer sk-test" {
		t.Fatalf("Ping 没带 key: %q", got)
	}
}
