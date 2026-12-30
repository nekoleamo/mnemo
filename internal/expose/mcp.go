// Package expose 把召回能力暴露成 MCP 上的**单工具**（tools/list ≤450 token 是硬约束）。
//
// 设计取舍：base 档只给模型一个工具 + mode 分派，而不是 recall/context/status 三个工具——
// 工具面每轮都进提示，多一个工具就多一份固定成本。
package expose

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nekoleamo/mnemo/internal/deep"
	"github.com/nekoleamo/mnemo/internal/project"
	"github.com/nekoleamo/mnemo/internal/reflect"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// ToolName 单工具名。
const ToolName = "mnemo"

// Instructions 会话级说明，硬上限 120 字符（超出就是每轮白烧 token）。
const Instructions = "本地历史记忆：先 mnemo(mode=recall) 查过去的决定与踩坑，要细节再用 mode=context。"

// ProtocolVersion 支持的 MCP 协议版本。
const ProtocolVersion = "2025-06-18"

// Server MCP stdio 服务。
type Server struct {
	db *store.DB
	rc *retrieve.Recaller

	// dbPath + writer：写路径（mode=remember）需要写连接，而 MCP 常驻进程默认**只读**打开
	// （召回不需要写，常驻进程也不该一直握着写锁）。所以写连接**按需**开一条、之后复用。
	dbPath   string
	once     sync.Once
	writer   *store.DB
	writeErr error
}

// New 构造服务（测试与只读宿主用；写路径要求传进来的库本身可写）。
func New(db *store.DB) *Server { return &Server{db: db, rc: retrieve.New(db)} }

// NewWithPath 带库路径的构造：写路径会按需另开一条写连接（命令行 `mnemo mcp` 用这个）。
func NewWithPath(db *store.DB, dbPath string) *Server {
	return &Server{db: db, dbPath: dbPath, rc: retrieve.New(db)}
}

// writeDB 取写句柄：句柄本身可写就直接用，否则按库路径惰性开一条。
func (s *Server) writeDB() (*store.DB, error) {
	if s.db.Writable() {
		return s.db, nil
	}
	if s.dbPath == "" {
		return nil, fmt.Errorf("记忆库是只读打开的：remember 需要可写句柄（重启 MCP 服务或检查库权限）")
	}
	s.once.Do(func() {
		w, err := store.Open(s.dbPath)
		if err != nil {
			s.writeErr = fmt.Errorf("打不开写连接：%w", err)
			return
		}
		s.writer = w
	})
	if s.writeErr != nil {
		return nil, s.writeErr
	}
	return s.writer, nil
}

// Close 关掉惰性开的写连接（常驻进程退出时用；只读句柄由调用方关）。
func (s *Server) Close() error {
	if s.writer != nil {
		return s.writer.Close()
	}
	return nil
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve 读 stdin 的行分隔 JSON，写 stdout。
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	dec := bufio.NewScanner(r)
	dec.Buffer(make([]byte, 0, 64<<10), 8<<20)
	enc := json.NewEncoder(w)
	for dec.Scan() {
		line := dec.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		resp, notify := s.handle(ctx, req)
		if notify {
			continue // 通知没有响应
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return dec.Err()
}

func (s *Server) handle(ctx context.Context, req rpcRequest) (rpcResponse, bool) {
	switch req.Method {
	case "initialize":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": ToolName, "version": "0.0.1"},
			"instructions":    Instructions,
		}}, false

	case "notifications/initialized", "initialized":
		return rpcResponse{}, true

	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}, false

	case "tools/list":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"tools": []any{ToolDef()},
		}}, false

	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Mode  string `json:"mode"`
				Query string `json:"query"`
				Deep  bool   `json:"deep"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "参数不合法"}}, false
		}
		if p.Name != ToolName {
			return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "未知工具: " + p.Name}}, false
		}
		text, err := s.Call(ctx, p.Arguments.Mode, p.Arguments.Query, p.Arguments.Deep)
		if err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32603, Message: err.Error()}}, false
		}
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"content": []any{map[string]any{"type": "text", "text": text}},
		}}, false
	}
	return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "未知方法: " + req.Method}}, false
}

// Call 执行一次工具调用，返回给模型的文本。
func (s *Server) Call(ctx context.Context, mode, query string, deepRerank bool) (string, error) {
	if mode == "status" {
		return s.statusText()
	}
	// reflect 不是召回模式：它摆证据、不带 mode 的字节预算语义。
	// 放在这里（而不是做成第七个 Mode）是因为 Mode 决定"返回多少候选、怎么裁",
	// 而 reflect 的输出形态是"结论 → 页 → 过程"的清单 —— 混进去会让 Mode 的语义变浑。
	// remember = 记忆块写入：agent 把这一步的结论写回库，
	// 落成 **pending** 笔记，人确认后才进召回。放在 mode 分派最前面：它不是检索。
	if mode == "remember" {
		return s.remember(query)
	}
	if mode == "reflect" && query != "" {
		res, err := reflect.Build(ctx, s.db, query, reflect.Opt{})
		if err != nil {
			return "", err
		}
		// 出口统一加框：模型看到的一切记忆都先被声明成数据（防提示注入）
		return retrieve.Frame(reflect.Render(res)), nil
	}
	m, err := retrieve.ParseMode(mode)
	if err != nil {
		return "", err
	}
	if query == "" {
		return retrieve.Frame(retrieve.NoHitText), nil
	}
	// 项目偏向只影响**笔记**的排序（事件那边没有项目轴）。
	// MCP 进程由 harness 在会话的工作目录里拉起，拿目录名当项目名最接近事实；
	// 猜不到/猜错时召回侧会自动放弃偏向（notes.go: hasNoteProject），不会藏东西。
	// 刻意不往工具 schema 里加 project 参数：那要给每一次请求都付 token。
	if deepRerank {
		out, err := s.callDeep(ctx, m, query)
		if err != nil {
			return "", err
		}
		return out, nil
	}
	// NoLog：记账改在下面走 store.LogActive（feedback.jsonl）。
	// MCP 常驻进程默认只读打开库，而 `LogQuery` 在只读连接上是空操作 —— 那就是
	// "MCP 召回从来没进过统计"的根因（2026-12-01）。
	res, err := s.rc.SearchWith(ctx, query, m, retrieve.Options{Project: cwdProject(), NoLog: true})
	if err != nil {
		return "", err
	}
	s.logActive(string(m), query, res.Hits, res.Bytes, res.Stats.LatencyMS, res.Stats.Returned)
	return retrieve.Frame(res.Text), nil
}

// logActive 把一次主动查询记到 feedback.jsonl（与 CLI 的 `recall` 同一口径）。
// 失败一律忽略：记账不应该让 agent 的召回失败。
func (s *Server) logActive(mode, query string, hits []retrieve.Hit, bytes, latencyMS, resultN int) {
	if s.dbPath == "" {
		return
	}
	sids := make([]string, 0, len(hits))
	for _, h := range hits {
		if h.SessionID != "" {
			sids = append(sids, h.SessionID)
		}
	}
	proj := ""
	if len(hits) > 0 {
		proj = hits[0].Project
	}
	store.LogActive(s.dbPath, mode, query, proj, store.EntryMCP, resultN, bytes, latencyMS, sids)
}

// callDeep 深挖重排这一路（MCP 的 `deep:true`）。
//
// 为什么与 CLI 的 `recall --deep` 共用 internal/deep：两份实现迟早分叉；
// 而"分叉"在这条路上表现为"命令行能深挖、agent 不能"——这正是本项要修的那个洞。
//
// 三件事与 CLI 不同，都是有意的：
//   - **拿 20 条候选**（与 CLI 一致）：MCP 默认 mode 的预算只有 3~8 条，重排没有选择余地；
//   - **重排后重新渲染**（RenderWith）：不重新裁预算的话，排到第一的答案也进不了那 800 B；
//   - **前提缺一条就报错**：agent 显式要了深挖，静默退回普通召回是最坏的行为（它以为自己拿到了排序好的结果）。
func (s *Server) callDeep(ctx context.Context, m retrieve.Mode, query string) (string, error) {
	tmpl, err := deep.Ready(s.db)
	if err != nil {
		return "", err
	}
	hits, st, err := s.rc.Recall(ctx, query, retrieve.Options{Limit: 20, Project: cwdProject()})
	if err != nil {
		return "", err
	}
	note := ""
	if skip, why := deep.Gate(query, hits); skip {
		note = "深挖跳过：" + why
	} else if rh, e, ok := deep.CacheGet(s.db, query, hits); ok {
		hits, note = rh, deep.CacheNote(e)
	} else {
		orig := hits
		hits, note = deep.Rerank(ctx, tmpl, query, hits, 5*time.Minute)
		deep.CachePut(s.db, query, orig, hits, tmpl)
	}
	res := retrieve.RenderWith(m, hits, st)
	s.logActive(string(m), query, res.Hits, res.Bytes, st.LatencyMS, st.Returned)
	out := res.Text
	if note != "" {
		out += "\n\n（" + note + "）"
	}
	return retrieve.Frame(out), nil
}

// 记忆块写入：agent 把结论写回库。
//
// 三条硬约束（都在下面代码里）：
//  1. **只写 pending**：模型写的结论必须人确认（`mnemo note state <id> accepted`）才进召回 ——
//     否则 agent 一次误判就会把自己造的记忆当成"历史证据"再读回来，自我强化没有尽头；
//  2. **必须带来源会话**：点不回会话的记忆等于凭空出现，事后没人能查它从哪来。
//     harness 没传会话 id 就**直接拒写**（宁可少做，不可悄悄写一条没主的记忆）；
//  3. **只在 pro 档**：base 档的承诺是"纯读取、零模型"，写回是记忆变更，属于 pro 的写路径。
const (
	rememberMaxRunes = 300
	rememberState    = "pending"
)

// rememberSession 取"这次 MCP 调用属于哪个会话"。
//
// 优先级：MNEMO_SESSION（mnemo 自己的约定）→ PI_SESSION_ID（pi 原生）。
// 值里还带 `${` 说明 harness 没展开占位符（比如给 Claude Code 配了 pi 的变量名），
// 当"没有"处理 —— 静默写一条 source_session='${PI_SESSION_ID}' 的记录比拒写糟得多。
func rememberSession() string {
	for _, k := range []string{"MNEMO_SESSION", "PI_SESSION_ID"} {
		v := strings.TrimSpace(os.Getenv(k))
		if v == "" || strings.Contains(v, "${") {
			continue
		}
		return v
	}
	return ""
}

// remember 写一条 pending 笔记。
func (s *Server) remember(text string) (string, error) {
	if !tier.Usable(s.db, "mcp-remember") {
		// 被总开关关掉时切 pro 也不生效，不能归因成「只在 pro 档可用」（2026-12-30 审查）。
		if reason := tier.KillReason("mcp-remember"); reason != "" {
			return "", fmt.Errorf("%s", reason)
		}
		return "", fmt.Errorf("remember 只在 pro 档可用（mnemo init --tier pro）：base 档的承诺是纯读取")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("remember 需要一句话结论：放在 query 里（≤%d 字）", rememberMaxRunes)
	}
	if n := len([]rune(text)); n > rememberMaxRunes {
		return "", fmt.Errorf("remember 的结论 %d 字，超 %d 字上限（长结论拆成几条，或写成笔记：mnemo note add）", n, rememberMaxRunes)
	}
	sid := rememberSession()
	if sid == "" {
		return "", fmt.Errorf("remember 需要来源会话：启动 MCP 服务时给环境变量 MNEMO_SESSION（或 PI_SESSION_ID）—— " +
			"写进去的记忆必须能点回会话，否则就是凭空出现的记忆")
	}
	if exists, err := s.db.NoteTextExists(text); err == nil && exists {
		return "已经记过了（同一条结论在库里，跳过）", nil
	}
	wdb, err := s.writeDB()
	if err != nil {
		return "", err
	}
	id, err := wdb.AddNote(store.Note{
		Project:       cwdProject(),
		Kind:          "fact",
		State:         rememberState,
		Text:          text,
		SourceSession: sid,
		Tags:          `{"via":"mcp"}`,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("已记下 #%d（pending：人确认后才进召回）", id), nil
}

// statusText 统计一行：库大小 / 会话数 / 事件数 / 各源新鲜度。
func (s *Server) statusText() (string, error) {
	srcs, err := s.db.SourceHealthAll()
	if err != nil {
		return "", err
	}
	counts, err := s.db.CountsNow()
	if err != nil {
		return "", err
	}
	size, _, _ := s.db.Stat()
	line := fmt.Sprintf("库 %.0fMB · %d 会话 / %d 事件", float64(size)/(1<<20), counts.Sessions, counts.Events)
	for _, src := range srcs {
		state := "正常"
		if !src.Enabled {
			state = "停用"
		} else if src.LastError != "" {
			state = "上次失败"
		} else if src.LastOKAt == 0 {
			state = "从未索引"
		} else if age := time.Since(time.UnixMilli(src.LastOKAt)); age > 24*time.Hour {
			state = fmt.Sprintf("停更 %.0f 小时", age.Hours())
		}
		line += fmt.Sprintf(" · 源 %s %s", src.ID, state)
	}
	return line, nil
}

// ToolDef 单工具定义（序列化后占多少 token 是硬指标）。
func ToolDef() map[string]any {
	return map[string]any{
		"name":        ToolName,
		"description": "本地历史记忆检索：过去会话里做过的决定、踩过的坑、跑过的命令。mode=recall 先粗看，要细节用 context，问「当初为什么这么定」用 reflect。",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"mode": map[string]any{
					"type": "string",
					"enum": []string{"recall", "context", "fix", "orient", "blame", "reflect", "status", "remember"},
				},
				"query": map[string]any{"type": "string", "description": "1~3 个具体词：错误原文/文件路径/命令；remember 时放那句结论"},
				"deep": map[string]any{"type": "boolean",
					"description": "深挖重排（pro + 已配 llm_cmd；≈16 s，默认关）"},
			},
			"required": []string{"mode"},
		},
	}
}

// cwdProject 当前工作目录的项目短名（笔记的 project 字段写的就是这种键）。
//
// 以前这里是裸 filepath.Base，与 cmd 侧、retrieve 侧两份实现输出不同 →
// MCP 侧给出的项目键对不上库里写的键，笔记的项目偏向就静默失效。现统一走 internal/project。
func cwdProject() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return project.Normalize(wd)
}

// ToolsListJSON 序列化后的 tools/list 结果（用于量 token 与自测）。
func ToolsListJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"tools": []any{ToolDef()}})
}
