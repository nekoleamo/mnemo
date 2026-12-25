// Package vector 是 pro 档的查询向量化客户端：只对接「OpenAI 兼容 /v1/embeddings」的本地服务。
//
// 为什么单独一个包：它是 mnemo 唯一的外部依赖（网络调用），必须能整体关掉、能被打桩测试、
// 而且绝不能出现在 base 档的运行路径上（base 的红线是"运行时零模型调用"）。
package vector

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

// 没有内置默认目标：调用方必须显式给地址与模型名（2026-11-28 改）。
//
// 以前这里回退到本机 127.0.0.1:18201 + Qwen3-Embedding-0.6B，看着像"开箱即用"，
// 实际是把作者机器的服务地址写成了全世界的默认值 —— 别人机器上没这个服务，
// pro 档就变成"每轮静默失败"。现在 DefaultDim 仍保留（它描述主流 0.6B 模型的维度，
// 不充当配置），地址与模型名必须来自 `mnemo model set embed_url/embed_model` 或环境变量。
const (
	DefaultDim = 1024
)

// Client 一个 OpenAI 兼容的 embedding 客户端。
type Client struct {
	base  string
	model string
	key   string // 可选：远程 OpenAI 兼容服务（第三方托管服务）要 Bearer；本地 llama.cpp 不需要
	http  *http.Client
}

// Base 服务地址（调用方用它决定并发等策略，避免把 URL 在两处各存一份）。
func (c *Client) Base() string { return c.base }

// New 构造客户端。timeout 是单次请求上限（含服务端排队），不是整体预算。
//
// baseURL / model 为空时**不猜**：空的 base 会退回成相对 URL，报出来的错误
// 看起来像代码 bug 而不像"你没配"，所以这里显式报错（调用方得先 ResolveEmbed 并检查 Configured）。
func New(baseURL, model string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &Client{
		base:  strings.TrimRight(baseURL, "/"),
		model: model,
		http:  &http.Client{Timeout: timeout},
	}
}

// Unconfigured 是否缺少地址或模型名（调用方用它给出"先配置"的报错，而不是拿空地址去请求）。
func (c *Client) Unconfigured() bool {
	return strings.TrimSpace(c.base) == "" || strings.TrimSpace(c.model) == ""
}

// Model 当前模型名（写进库、给 stats 看）。
func (c *Client) Model() string { return c.model }

// WithKey 设置 Bearer 令牌（链式，保持 New 的签名不变）。
// 只从环境变量读（变量名由 embed_key_env 指定，默认 MNEMO_EMBED_KEY），绝不写进库、不打印。
func (c *Client) WithKey(key string) *Client {
	c.key = strings.TrimSpace(key)
	return c
}

// auth 给请求带上 Bearer（有 key 才带）。
func (c *Client) auth(req *http.Request) {
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
}

type embedRequest struct {
	Input []string `json:"input"`
	Model string   `json:"model"`
}

type embedResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Embed 批量向量化。返回顺序与入参一致；条数不符按错误处理（宁可不召回，不要错位）。
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(embedRequest{Input: texts, Model: c.model})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.auth(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding 服务不可用（%s）: %w", c.base, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embedding 服务返回 %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	var out embedResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("解析 embedding 响应: %w", err)
	}
	if out.Error != nil {
		return nil, fmt.Errorf("embedding 服务报错: %s", out.Error.Message)
	}
	if len(out.Data) != len(texts) {
		return nil, fmt.Errorf("向量条数不符：入参 %d，返回 %d", len(texts), len(out.Data))
	}
	vecs := make([][]float32, len(texts))
	for _, d := range out.Data {
		if d.Index < 0 || d.Index >= len(vecs) {
			return nil, fmt.Errorf("向量下标越界: %d", d.Index)
		}
		vecs[d.Index] = d.Embedding
	}
	// 维度必须一致（换模型后建新向量，混用等于乱码）
	dim := len(vecs[0])
	for i, v := range vecs {
		if len(v) != dim {
			return nil, fmt.Errorf("第 %d 条向量维度 %d，与首条 %d 不一致", i, len(v), dim)
		}
	}
	return vecs, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// Ping 探活：GET /v1/models 能通就算服务在（比直接打 embedding 便宜，也不占模型排队）。
// 用途是"派生层自动刷新"这类可跳过的路径——服务没起就安静跳过，不必让整条命令失败。
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1/models", nil)
	if err == nil {
		c.auth(req)
	}
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("embedding 服务不可用（%s）: %w", c.base, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("embedding 服务探活返回 %d", resp.StatusCode)
	}
	return nil
}
