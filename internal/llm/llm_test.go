package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestChatParsesAndNormalizes 端点路径 /v1 的有无不影响调用；响应解析成纯文本。
func TestChatParsesAndNormalizes(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if got := r.Header.Get("Authorization"); got != "Bearer k" {
			t.Errorf("Authorization = %q", got)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["temperature"] != float64(0) {
			t.Errorf("temperature 应该是 0（抽取类任务要可复现）: %v", body["temperature"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": " 结果 \n"}}},
		})
	}))
	defer srv.Close()

	for _, base := range []string{srv.URL, srv.URL + "/v1"} {
		out, err := New(base, "m", "k", time.Second).Chat(context.Background(), "sys", "u")
		if err != nil {
			t.Fatalf("base=%s: %v", base, err)
		}
		if out != "结果" {
			t.Fatalf("应去掉首尾空白，得到 %q", out)
		}
		if gotPath != "/v1/chat/completions" {
			t.Fatalf("base=%s 的请求路径 = %q", base, gotPath)
		}
	}
}

// TestChatErrorsAreActionable 401/429 要给出不同的话（key 不对 vs 限流），别都变成"返回非 200"。
func TestChatErrorsAreActionable(t *testing.T) {
	cases := []struct {
		code int
		want string
	}{
		{http.StatusUnauthorized, "key 不对"},
		{http.StatusTooManyRequests, "限流"},
		{http.StatusInternalServerError, "返回 500"},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.code)
			_, _ = w.Write([]byte(`{"error":"x"}`))
		}))
		_, err := New(srv.URL, "m", "", time.Second).Chat(context.Background(), "", "u")
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%d 的错误应含 %q，得到 %v", c.code, c.want, err)
		}
	}
}

// TestUnconfigured 空地址/空模型不许发请求（发出去的错误看起来像代码 bug）。
func TestUnconfigured(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&n, 1)
	}))
	defer srv.Close()
	if !New("", "m", "", time.Second).Unconfigured() {
		t.Fatal("空地址应判未配置")
	}
	if _, err := New("", "m", "", time.Second).Chat(context.Background(), "", "u"); err == nil {
		t.Fatal("未配置时应直接报错")
	}
	if n != 0 {
		t.Fatalf("未配置时不该发请求，实际 %d 次", n)
	}
}
