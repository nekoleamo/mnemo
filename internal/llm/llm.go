// Package llm 是 pro 档**可选**的内置 chat 客户端（OpenAI 兼容 /v1/chat/completions）。
//
// 为什么会有它（2026-11-28，方案 C）：此前 pro 的 LLM 只能走 `llm_cmd`（用户自己写批处理）。
// 成本可控、不发请求是优点，但"先写一个能吃 JSONL 的脚本"这一步把大多数人挡在门外 ——
// 于是那几项能力长期是空的。现在给一条不用写脚本的路：填三个配置项（地址/模型/key 环境变量）
// 就能用。
//
// 边界（写成代码约束，不是文档承诺）：
//   - 只在**离线任务**里被调用（`mnemo llm run` / 维护的自动轮 / `--deep`），召回主链路永不碰它；
//   - 与 llm_cmd **二选一，llm_cmd 优先**（那条路谁执行谁付费、可审计）；
//   - 每轮有调用次数上限（`llm_max_calls`，默认 6）：批处理一条命令能吃一整批，端点是一问一答；
//   - base 档连构造它都不该发生（档位闸门在调用方）。
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client 一个最小的 chat 客户端：只要"给 system+user，拿一段文本"。
type Client struct {
	base  string
	model string
	key   string
	http  *http.Client
}

// New 构造客户端。baseURL 可以是 `https://host/v1` 或 `https://host`（会自动补 /v1）。
func New(baseURL, model, key string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &Client{
		base:  strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		model: strings.TrimSpace(model),
		key:   strings.TrimSpace(key),
		http:  &http.Client{Timeout: timeout},
	}
}

// Unconfigured 缺少地址或模型名。
func (c *Client) Unconfigured() bool { return c.base == "" || c.model == "" }

// Model 当前模型名（写进库、给 status 看）。
func (c *Client) Model() string { return c.model }

func (c *Client) endpoint() string {
	if strings.HasSuffix(c.base, "/v1") {
		return c.base + "/chat/completions"
	}
	return c.base + "/v1/chat/completions"
}

// Chat 发一轮对话，返回 assistant 的纯文本。
//
// 不用流式：我们的调用都发生在离线批里，流式只增加解析复杂度。
// temperature 固定 0：抽取/重排这类任务要可复现，创意不是目标。
func (c *Client) Chat(ctx context.Context, system, user string) (string, error) {
	if c.Unconfigured() {
		return "", fmt.Errorf("端点通道没配（需要 llm_endpoint 与 llm_model）")
	}
	msgs := make([]map[string]string, 0, 2)
	if strings.TrimSpace(system) != "" {
		msgs = append(msgs, map[string]string{"role": "system", "content": system})
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": user})
	body, err := json.Marshal(map[string]any{
		"model":       c.model,
		"messages":    msgs,
		"temperature": 0,
		"stream":      false,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		// 401 与 429 要给不同的话：一个是"key 不对"，一个是"等一会儿/降配额"
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "", fmt.Errorf("端点返回 %d（key 不对或没权限）：检查 %s", resp.StatusCode, snippet(raw))
		case http.StatusTooManyRequests:
			return "", fmt.Errorf("端点返回 429（限流）：调小 llm_max_calls 或换时间再跑：%s", snippet(raw))
		}
		return "", fmt.Errorf("端点返回 %d：%s", resp.StatusCode, snippet(raw))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("解析响应失败: %w（%s）", err, snippet(raw))
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("响应里没有 choices：%s", snippet(raw))
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
}

// Ping 探活：真的发一次最小请求（1 个 token），比只看地址更可信。
//
// 为什么不用 /models：不少代理与网关不实现它，但 chat 一定能用 —— 探活要探"我要用的那条路"。
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.Chat(ctx, "", "ping")
	return err
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if r := []rune(s); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}
