package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// GUI 的 view-model 层：**每个页面/每个 /api 端点各一份结构体，但只有一处组装逻辑**。
//
// 这条是方案 §一 的硬约束落地：HTML 页面与 /api/* 吃同一个结构体、同一份查询，
// 所以不存在"界面上一套、CLI/脚本一套"。排序、过滤、分页、截断全在这里算完，
// 模板只负责显示（`{{if .Stale}}` 可以，算覆盖率/拼 SQL 不行）。
const (
	// uiPageSize 列表类页面的每页条数。事件流给大一点：读会话时"一屏翻完"比翻页重要。
	uiPageSize       = 50
	uiEventPageSize  = 100
	uiOverviewRecent = 5
	// uiEventInlineBytes 事件正文在列表里显示的上限，超过给「读全文」链接
	// （全文走 store 的 event_blobs，与 `mnemo blob --event` 同一份，不在这里重写）。
	uiEventInlineBytes = 2000
)

// errUINotFound 路由层的"没有这个东西"（handler 据此回 404，而不是 500）。
var errUINotFound = errors.New("找不到")

// ---------- 总览 ----------

// uiOverview /api/overview 的响应：整机快照 + 健康摘要 + 最近会话。
//
// configDump 是**直嵌**（不是重新定义一遍字段）：字段名契约只有一份，
// 与 `mnemo config dump` 共用同一个结构体与同一个 buildConfigDump。
type uiOverview struct {
	configDump
	Health uiHealth     `json:"health"`
	Recent []sessionRow `json:"recent"`
}

// uiHealth 健康摘要：`doctor` 的同一批判断按 level 分类后的计数。
//
// 计数不从文本猜：doctorReport 的结论行经 lineCollect 分类得到，
// 所以「终端说没问题、界面说有问题」这种分叉在结构上就不可能。
type uiHealth struct {
	Problems int        `json:"problems"`
	OK       int        `json:"ok"`
	Checks   []checkRow `json:"checks"`
}

func (s *uiServer) overviewVM() (uiOverview, error) {
	vm := uiOverview{configDump: buildConfigDump(s.db)}

	vm.Health = s.healthVM() // 体检摘要走 10 s 缓存（ui.go 的 uiHealthTTL）

	recent, err := s.sessionsVM(1, "", "")
	if err != nil {
		return vm, err
	}
	if len(recent.Rows) > uiOverviewRecent {
		recent.Rows = recent.Rows[:uiOverviewRecent]
	}
	vm.Recent = recent.Rows
	return vm, nil
}

// ---------- 会话列表 ----------

// uiSessions 会话列表页（分页 + `q` 标题/项目模糊匹配 + `project` 精确到子串）。
type uiSessions struct {
	Rows     []sessionRow `json:"rows"`
	Page     int          `json:"page"`
	PageSize int          `json:"page_size"`
	Pages    int          `json:"pages"`
	Total    int          `json:"total"`
	Q        string       `json:"q,omitempty"`
	Project  string       `json:"project,omitempty"`
	PrevHref string       `json:"prev_href,omitempty"`
	NextHref string       `json:"next_href,omitempty"`
}

func (s *uiServer) sessionsVM(page int, q, project string) (uiSessions, error) {
	if page < 1 {
		page = 1
	}
	vm := uiSessions{Page: page, PageSize: uiPageSize, Q: q, Project: project}
	rows, total, err := querySessionRows(s.db, sessionListFilter{
		Project: project, Q: q, Limit: uiPageSize, Offset: (page - 1) * uiPageSize,
	})
	if err != nil {
		return vm, err
	}
	vm.Rows = rows
	vm.Total = total
	vm.Pages = (total + uiPageSize - 1) / uiPageSize
	if vm.Pages == 0 {
		vm.Pages = 1
	}
	if page > vm.Pages {
		// 翻过界就落在最后一页（别回空表，也别改 URL）
		vm.Page = vm.Pages
		rows, _, err := querySessionRows(s.db, sessionListFilter{
			Project: project, Q: q, Limit: uiPageSize, Offset: (vm.Pages - 1) * uiPageSize,
		})
		if err != nil {
			return vm, err
		}
		vm.Rows = rows
	}
	params := url.Values{}
	if q != "" {
		params.Set("q", q)
	}
	if project != "" {
		params.Set("project", project)
	}
	if vm.Page > 1 {
		vm.PrevHref = uiHref("/sessions", params, vm.Page-1)
	}
	if vm.Page < vm.Pages {
		vm.NextHref = uiHref("/sessions", params, vm.Page+1)
	}
	return vm, nil
}

// ---------- 会话详情 ----------

// uiSession 会话详情页：元信息 + 文件 + 分页事件流。
type uiSession struct {
	Meta     sessionRow `json:"session"`
	Files    []string   `json:"files,omitempty"`
	Events   []uiEvent  `json:"events"`
	EventN   int        `json:"event_total"`
	Page     int        `json:"page"`
	PageSize int        `json:"page_size"`
	Pages    int        `json:"pages"`
	PrevHref string     `json:"prev_href,omitempty"`
	NextHref string     `json:"next_href,omitempty"`
}

// uiEvent 事件流一行。Full=true 表示列表里的正文被截断、要「读全文」链接。
type uiEvent struct {
	ID   int64  `json:"id"`
	Turn int    `json:"turn"`
	Role string `json:"role"`
	Kind string `json:"kind"`
	Tool string `json:"tool,omitempty"`
	Text string `json:"text"`
	Full bool   `json:"truncated,omitempty"`
	When string `json:"when"`
	Href string `json:"href,omitempty"`
}

// sessionVM 取一个会话的事件流（id 支持 8 位前缀，与 CLI 的 resolveSession 同一套）。
func (s *uiServer) sessionVM(prefix string, page int) (uiSession, error) {
	var vm uiSession
	sid, err := resolveSession(s.db, prefix)
	if err != nil {
		return vm, fmt.Errorf("%w（%v）", errUINotFound, err)
	}
	if page < 1 {
		page = 1
	}
	vm.Page = page
	vm.PageSize = uiEventPageSize

	var meta sessionRow
	if err := s.db.R().QueryRow(`SELECT id, COALESCE(project,''), COALESCE(harness,''), COALESCE(title,''),
		started_at, COALESCE(turn_count,0),
		(SELECT COUNT(*) FROM events e WHERE e.session_id = s.id)
		FROM sessions s WHERE id = ?`, sid).
		Scan(&meta.ID, &meta.Project, &meta.Harness, &meta.Title, &meta.StartedAt, &meta.Turns, &meta.Events); err != nil {
		return vm, err
	}
	meta.Short = shortSession(meta.ID)
	meta.When = agoText(meta.StartedAt)
	vm.Meta = meta
	vm.EventN = meta.Events
	vm.Pages = (meta.Events + uiEventPageSize - 1) / uiEventPageSize
	if vm.Pages == 0 {
		vm.Pages = 1
	}
	if page > vm.Pages {
		page = vm.Pages
		vm.Page = page
	}
	// 分页用 id 游标下限排序（ORDER BY id 与写库顺序一致，翻页才稳定）。
	rows, err := s.db.R().Query(`SELECT id, turn_idx, role, kind, COALESCE(tool_name,''), ts,
		CAST(substr(CAST(text AS BLOB),1,?) AS TEXT), length(CAST(text AS BLOB))
		FROM events WHERE session_id = ? ORDER BY id LIMIT ? OFFSET ?`,
		uiEventInlineBytes, sid, uiEventPageSize, (page-1)*uiEventPageSize)
	if err != nil {
		return vm, err
	}
	defer rows.Close()
	for rows.Next() {
		var e uiEvent
		var ts int64
		var fullLen int
		if err := rows.Scan(&e.ID, &e.Turn, &e.Role, &e.Kind, &e.Tool, &ts, &e.Text, &fullLen); err != nil {
			return vm, err
		}
		// 按字节截断会切出半个汉字（SQLite 侧按 BLOB 切），去掉残字节
		e.Text = trimUTF8Tail(e.Text)
		e.Full = fullLen > len(e.Text)
		e.When = agoText(ts)
		if e.Full {
			e.Href = "/sessions/" + sid + "/events/" + strconv.FormatInt(e.ID, 10)
		}
		vm.Events = append(vm.Events, e)
	}
	if err := rows.Err(); err != nil {
		return vm, err
	}
	params := url.Values{}
	vm.PrevHref = uiHref("/sessions/"+sid, params, page-1)
	vm.NextHref = uiHref("/sessions/"+sid, params, page+1)
	if page <= 1 {
		vm.PrevHref = ""
	}
	if page >= vm.Pages {
		vm.NextHref = ""
	}
	if files, err := s.db.SessionFiles(sid, 50); err == nil {
		vm.Files = files
	}
	return vm, nil
}

// ---------- 笔记 ----------

// uiNotes 笔记页：`state`/`kind`/`project` 过滤 + pending 置顶。
//
// Kinds/States 给筛选下拉用：取值来自 store 的同一个常量表，
// 不在模板里再写一份（写死一份，以后加一个 kind 界面上就选不到）。
type uiNotes struct {
	Rows    []uiNoteRow `json:"rows"`
	Total   int         `json:"total"`
	Pending int         `json:"pending"`
	Kind    string      `json:"kind,omitempty"`
	State   string      `json:"state,omitempty"`
	Project string      `json:"project,omitempty"`
	Kinds   []string    `json:"kinds"`
	States  []string    `json:"states"`
	// Refine 改写面板（pro 档离线两段式）：界面只提供“导出一份 JSONL / 把改写结果上传回来”，
	// mnemo 自己永远不发模型请求 —— 这是与 `note refine --export/--import` 同一套取数。
	Refine uiNotesRefine `json:"refine"`
}

// uiNotesRefine “改写”面板的状态：不可用时必须把**原因**写出来。
//
// 只画一个禁用的按钮是坑：用户会以为是界面 bug，而实际上是“档位是 base”或
// “note-refine 开关没开”——这两句话 CLI 里早就说清楚了，界面不该比 CLI 粗。
type uiNotesRefine struct {
	Available  bool   `json:"available"`
	Reason     string `json:"reason,omitempty"`
	PendingN   int    `json:"pending_n"`
	ProvisN    int    `json:"provisional_n"`
	Acceptable int    `json:"acceptable"` // 导入后可直接 accept 的总量（两种状态合计）
	CSRF       string `json:"-"`
}

// uiNoteRow 一行笔记：原文 + 显示用的相对时间（模板不做时间格式化）。
type uiNoteRow struct {
	store.Note
	When string `json:"when"`
}

func (s *uiServer) notesVM(kind, state, project string) (uiNotes, error) {
	vm := uiNotes{Kind: kind, State: state, Project: project,
		Kinds: store.NoteKinds, States: store.NoteStates}
	notes, err := s.db.ListNotes(project, kind, state, 500)
	if err != nil {
		return vm, err
	}
	// pending 置顶：待办的先看（同一档内保持 ListNotes 的 updated_at DESC）。
	// 排序在 Go 侧做，模板只管按顺序画（sort.SliceStable 保证同档不乱序）。
	sort.SliceStable(notes, func(i, j int) bool {
		return notes[i].State == "pending" && notes[j].State != "pending"
	})
	for _, n := range notes {
		if n.State == "pending" {
			vm.Pending++
		}
		if n.State == "provisional" {
			vm.Refine.ProvisN++
		}
		vm.Rows = append(vm.Rows, uiNoteRow{Note: n, When: agoText(n.UpdatedAt)})
	}
	vm.Refine = s.refineVM(vm.Pending, vm.Refine.ProvisN)
	vm.Total = len(vm.Rows)
	return vm, nil
}

// refineVM 改写面板能不能用：与 CLI 的 requireTierFor/Enabled 同一批判据。
//
// 判据只有两条（档位、能力开关），llm_cmd 不在内：导出/导入本来就不发模型请求，
// 没配 llm_cmd 只意味着“自动改写会跳过”，手动拿 JSONL 去跑自己的批处理仍然可以。
func (s *uiServer) refineVM(pending, provisional int) uiNotesRefine {
	vm := uiNotesRefine{PendingN: pending, ProvisN: provisional, CSRF: s.token, Acceptable: pending + provisional}
	t := tier.Resolve(s.db.Tier())
	switch {
	case !tier.Allows(t, "note-refine"):
		// 被总开关关掉时切 pro 也不生效，不能归因成 base 档。
		if reason := tier.KillReason("note-refine"); reason != "" {
			vm.Reason = reason
		} else {
			vm.Reason = "当前是 base 档：改写是 pro 档能力（mnemo init --tier pro）"
		}
		return vm
	case !modelcfg.Enabled(s.db, "note-refine"):
		vm.Reason = "note-refine 开关没开（mnemo model on note-refine）"
		return vm
	}
	vm.Available = true
	return vm
}

// ---------- 页 ----------

// uiPages 页列表：stale / pinned 标记 + 成员数（成员数 = 页的 Sessions 长度）。
type uiPages struct {
	Rows    []uiPageRow `json:"rows"`
	Total   int         `json:"total"`
	Stale   int         `json:"stale"`
	Pinned  int         `json:"pinned"`
	Project string      `json:"project,omitempty"`
}

// uiPageRow 一行页：全文 + 相对时间。正文不在列表里整段倒出来（页面会变成几 MB）。
type uiPageRow struct {
	store.Page
	When      string `json:"when"`
	SessionsN int    `json:"sessions_n"`
	ContentN  int    `json:"content_n"`
}

func (s *uiServer) pagesVM(project string) (uiPages, error) {
	vm := uiPages{Project: project}
	pages, err := s.db.ListPages(project, 500)
	if err != nil {
		return vm, err
	}
	for _, p := range pages {
		if p.Stale {
			vm.Stale++
		}
		if p.Pinned {
			vm.Pinned++
		}
		vm.Rows = append(vm.Rows, uiPageRow{
			Page: p, When: agoText(p.UpdatedAt), SessionsN: len(p.Sessions),
			ContentN: len(p.ContentMD),
		})
	}
	vm.Total = len(vm.Rows)
	return vm, nil
}

// ---------- 卡 ----------

// uiCards 会话卡列表（派生层，maintain 重建）。
type uiCards struct {
	Rows    []uiCardRow `json:"rows"`
	Total   int         `json:"total"`
	NoLead  int         `json:"no_lead"`
	Project string      `json:"project,omitempty"`
}

// uiCardRow 一行卡：显示用的短 id / 时间 / lead 是否为空。
//
// LeadEmpty 单独给一个布尔：§82 的 override 语义是"有 lead 才走 lead"，
// 空 lead 的卡在注入首屏那条路是静默失效的，界面上必须能一眼看出来。
type uiCardRow struct {
	store.Card
	Short     string `json:"short"`
	When      string `json:"when"`
	LeadEmpty bool   `json:"lead_empty"`
}

func (s *uiServer) cardsVM(project string) (uiCards, error) {
	vm := uiCards{Project: project}
	cards, err := s.db.ListCards(project, 500)
	if err != nil {
		return vm, err
	}
	for _, c := range cards {
		row := uiCardRow{Card: c, Short: shortSession(c.SessionID), When: agoText(c.TS),
			LeadEmpty: strings.TrimSpace(c.Lead) == ""}
		// 摘要按显示截断：整段进 HTML 会让列表页变成几百 KB（500 张卡实测 620 KB）
		row.Digest = oneLine(c.Digest, 400)
		if row.LeadEmpty {
			vm.NoLead++
		}
		vm.Rows = append(vm.Rows, row)
	}
	vm.Total = len(vm.Rows)
	return vm, nil
}

// ---------- 事实层（§93） ----------

// uiFacts 事实层只读页。
//
// 为什么界面上要有这一页（CLI 已经有 `fact ls`）：事实的卖点是"每条带出处可核对"，
// 而**核对的动作是跳回那个会话** —— CLI 里只能看文本，界面上出处是链接，
// 一步就到 `/sessions/{id}`。这是"能核对"和"看起来有出处"的区别。
type uiFacts struct {
	Rows      []uiFactRow `json:"rows"`
	Total     int         `json:"total"`
	Active    int         `json:"active"`
	ShowAll   bool        `json:"show_all"`
	Project   string      `json:"project,omitempty"`
	NoSession int         `json:"no_session"` // 没有来源会话的条数（旧数据/手工写入）
}

// uiFactRow 一行事实：出处给成可点的会话链接。
type uiFactRow struct {
	store.Fact
	When   string   `json:"when"`
	Short  string   `json:"short"`  // 来源会话短 id
	Events []string `json:"events"` // 出处事件 id（显示用）
}

func (s *uiServer) factsVM(project string, showAll bool) (uiFacts, error) {
	vm := uiFacts{Project: project, ShowAll: showAll}
	state := ""
	if showAll {
		state = "all"
	}
	facts, err := s.db.ListFacts(project, state, 2000)
	if err != nil {
		return vm, err
	}
	for _, f := range facts {
		row := uiFactRow{Fact: f, When: agoText(f.BuiltAt)}
		if f.SessionID != "" {
			row.Short = shortSession(f.SessionID)
		} else {
			vm.NoSession++
		}
		for _, id := range parseEventIDs(f.EventIDs) {
			row.Events = append(row.Events, fmt.Sprint(id))
		}
		if f.State == "active" {
			vm.Active++
		}
		vm.Rows = append(vm.Rows, row)
	}
	vm.Total = len(vm.Rows)
	return vm, nil
}

// ---------- 文档 ----------

// uiDocs 文档索引页：规模、根目录、文件清单（增量是按根目录整块重建的）。
type uiDocs struct {
	Docs      int         `json:"docs"`
	Chunks    int         `json:"chunks"`
	BytesText string      `json:"bytes_text"`
	Updated   string      `json:"updated"` // 最后一次索引的相对时间
	Roots     []uiDocRoot `json:"roots"`
	Rows      []uiDocRow  `json:"rows"`
	Root      string      `json:"root,omitempty"`
}

// uiDocRoot 一个根目录的规模（文档页按根目录分组显示）。
type uiDocRoot struct {
	Root   string `json:"root"`
	Docs   int    `json:"docs"`
	Chunks int    `json:"chunks"`
}

// uiDocRow 一行文档：显示用的相对时间与体积。
type uiDocRow struct {
	Root     string `json:"root"`
	Rel      string `json:"rel"`
	Lang     string `json:"lang"`
	Chunks   int    `json:"chunks"`
	SizeText string `json:"size_text"`
	When     string `json:"when"`
}

func (s *uiServer) docsVM(root string) (uiDocs, error) {
	vm := uiDocs{Root: root}
	st, err := s.db.DocStats()
	if err != nil {
		return vm, err
	}
	vm.Docs, vm.Chunks = st.Docs, st.Chunks
	vm.BytesText = humanBytes(st.Bytes)
	vm.Updated = agoText(st.UpdatedAt)
	roots, err := s.db.DocRoots()
	if err != nil {
		return vm, err
	}
	for _, r := range roots {
		d, c, err := s.db.DocRootCounts(r)
		if err != nil {
			return vm, err
		}
		vm.Roots = append(vm.Roots, uiDocRoot{Root: r, Docs: d, Chunks: c})
	}
	docs, err := s.db.ListDocs(root, 500)
	if err != nil {
		return vm, err
	}
	for _, d := range docs {
		vm.Rows = append(vm.Rows, uiDocRow{Root: d.Root, Rel: d.Rel, Lang: d.Lang,
			Chunks: d.Chunks, SizeText: humanBytes(int64(d.Bytes)), When: agoText(d.MTime)})
	}
	return vm, nil
}

// ---------- 召回调试台（M3） ----------

// 调试台的夹逼边界：limit 大到 50 就够看清楚排序，切片给到 4 KB 已经能读完整段
// （再大就不是"调试召回"而是"读全文"了，那件事走会话详情页）。
const (
	uiRecallMaxLimit = 50
	uiRecallMaxSnip  = 4000
)

// uiCapTestTimeout 界面探活的超时。CLI 用 10 s（人在终端等得起、冷启动也慢），
// 界面不能把浏览器吊 10 秒 —— 3 s 内没有结论，就等于"不可用"。
const uiCapTestTimeout = 3 * time.Second

// uiRecall 召回调试台（M3）：问一句，看每一路交了多少候选、谁被排到前面。
//
// 它**只调** retrieve.Recaller.Recall —— 权重、RRF、门限、切片全在 internal/retrieve;
// 这里只做界面该做的三件事：把查询串递进去、把 Stats/Hits 摊成模板能画的行、把候选计数排好序。
//
// 两个看着像"界面开关"的东西其实是**进程级**的，与 CLI 完全同一条路径：
// 档位（MNEMO_TIER）与文档尾部（MNEMO_DOC_TAIL / MNEMO_DOC_MODE）都由环境变量决定。
// 界面只显示当前值与来源，**不在请求里 os.Setenv** —— 那是进程全局写，
// 两个标签页同时查会互相串档位。要对照 base/pro：另起一个
// `mnemo ui --tier base --addr 127.0.0.1:18401`（同一个库，两套档位并排看）。
//
// query/hits/stats 三个键与 `mnemo recall --json` 同名字（hits/stats 直接嵌 retrieve 的类型）：
// JSON 契约只有一份，改成别的键名就等于悄悄改了契约。
type uiRecall struct {
	Query string         `json:"query"`
	Hits  []retrieve.Hit `json:"hits"`
	Stats retrieve.Stats `json:"stats"`

	Rows []uiRecallHit `json:"-"` // 模板用的摊平行（JSON 里不需要两份）

	Ran      bool           `json:"ran"` // 有没有真的查过（空查询只显示表单）
	Limit    int            `json:"limit"`
	Snippet  int            `json:"snippet"`
	Project  string         `json:"project,omitempty"`
	Tier     string         `json:"tier"`
	TierFrom string         `json:"tier_source"`
	DocTail  string         `json:"doc_tail"`
	DocMode  string         `json:"doc_mode"`
	DocFrom  string         `json:"doc_tail_source"`
	NoLog    bool           `json:"no_log"`
	Lanes    []uiRecallLane `json:"-"`
	Notice   string         `json:"notice,omitempty"`
}

// uiRecallLane 一路候选的条数（Stats.Cands 是有序映射不了的 map，排序在 Go 侧做）。
type uiRecallLane struct {
	Name string `json:"name"`
	N    int    `json:"n"`
}

// uiRecallHit 一条命中摊平后的显示行。Tail=true 的是"另见文档"（伪会话 id，没有会话页可点）。
type uiRecallHit struct {
	Rank     int      `json:"rank"`
	Session  string   `json:"session_id"`
	Short    string   `json:"short"`
	Project  string   `json:"project,omitempty"`
	Title    string   `json:"title,omitempty"`
	When     string   `json:"when,omitempty"`
	Score    float64  `json:"score"`
	ScoreS   string   `json:"score_s"`
	Matches  int      `json:"matches"`
	Lanes    []string `json:"lanes"`
	LanesS   string   `json:"lanes_s"`
	Tail     bool     `json:"tail,omitempty"`
	Role     string   `json:"role,omitempty"`
	Kind     string   `json:"kind,omitempty"`
	Tool     string   `json:"tool,omitempty"`
	Turn     int      `json:"turn_idx"`
	Text     string   `json:"text"`
	Href     string   `json:"href,omitempty"`      // 会话页（文档尾部没有）
	FullHref string   `json:"full_href,omitempty"` // 事件全文（走 eventFullText 同一份逻辑）
}

// recallVM 组装调试台。查询为空时不调 Recall：
// 一次召回 p50 ~41 ms 且会读一堆 FTS，没必要为了画一张空表单去跑。
func (s *uiServer) recallVM(r *http.Request) (uiRecall, error) {
	def := retrieve.DefaultOptions()
	vm := uiRecall{
		Query:    strings.TrimSpace(r.URL.Query().Get("q")),
		Tier:     string(tier.Resolve(s.db.Tier())),
		TierFrom: "库 meta.tier",
		DocMode:  retrieve.DocModeName(),
		DocTail:  "关",
		NoLog:    true, // 调试台反复试问：不写 query_log（否则"用户真问过什么"的统计全是试错）
		Hits:     []retrieve.Hit{},
		Lanes:    []uiRecallLane{},
	}
	if v := strings.TrimSpace(os.Getenv("MNEMO_TIER")); v != "" {
		vm.TierFrom = "环境变量 MNEMO_TIER=" + v
	}
	var notes []string
	vm.Limit, notes = uiClamp(uiInt(r, "limit", def.Limit), 1, uiRecallMaxLimit, "limit", notes)
	vm.Snippet, notes = uiClamp(uiInt(r, "snippet", def.Snippet), 80, uiRecallMaxSnip, "snippet", notes)
	vm.Notice = strings.Join(notes, "；")
	vm.Project = currentProject(r.URL.Query().Get("project"))

	rc := retrieve.New(s.db)
	// 尾部状态问召回器本体（rc.DocTailOn）：别在界面里再判一遍环境变量。
	if rc.DocTailOn() {
		vm.DocTail = "开"
	}
	switch v := strings.TrimSpace(os.Getenv("MNEMO_DOC_TAIL")); {
	case v != "":
		vm.DocFrom = "环境变量 MNEMO_DOC_TAIL=" + v
	case vm.DocTail == "开":
		vm.DocFrom = "库里有文档索引（默认开）"
	default:
		vm.DocFrom = "库里没有文档索引（默认关）"
	}
	if vm.Query == "" {
		return vm, nil
	}

	hits, st, err := rc.Recall(r.Context(), vm.Query, retrieve.Options{
		Limit: vm.Limit, Snippet: vm.Snippet, Project: vm.Project, NoLog: true,
	})
	if err != nil {
		return vm, err
	}
	vm.Ran, vm.Hits, vm.Stats = true, hits, st
	for name, n := range st.Cands {
		vm.Lanes = append(vm.Lanes, uiRecallLane{Name: name, N: n})
	}
	// 候选多的路排前面（"哪几路真的交出了东西"一眼能看出来），同数按名字排。
	sort.Slice(vm.Lanes, func(i, j int) bool {
		if vm.Lanes[i].N != vm.Lanes[j].N {
			return vm.Lanes[i].N > vm.Lanes[j].N
		}
		return vm.Lanes[i].Name < vm.Lanes[j].Name
	})
	for i, h := range hits {
		vm.Rows = append(vm.Rows, uiRecallRow(i+1, h))
	}
	return vm, nil
}

// uiRecallRow 一条 Hit → 显示行。
//
// 召回结果里混着三种“伪会话”（前缀自带语义，见 retrieve/notes.go、pages.go、docs.go）：
//   - `page:N` 有页详情页，可以链接；
//   - `note:N` 没有笔记详情页（笔记只有列表），只显示原文；
//   - `doc:N` 是文档尾部的“另见参考”，既不分排名也没有页。
//
// 不管哪一种，都不能拿它去拼 /sessions/ —— 那会变成一个必 404 的链接。
func uiRecallRow(rank int, h retrieve.Hit) uiRecallHit {
	row := uiRecallHit{
		Rank: rank, Session: h.SessionID, Short: shortSession(h.SessionID),
		Project: h.Project, Title: h.Title, Score: h.Score,
		ScoreS: fmt.Sprintf("rrf=%.4f", h.Score), Matches: h.Matches,
		Lanes: h.Lanes, LanesS: strings.Join(h.Lanes, "+"), Tail: h.Tail,
		Role: h.Event.Role, Kind: h.Event.Kind, Tool: h.Event.Tool, Turn: h.Event.TurnIdx,
		Text: trimUTF8Tail(h.Event.Text),
	}
	if h.StartedAt > 0 {
		row.When = agoText(h.StartedAt)
	}
	switch {
	case h.Tail:
		// 文档尾部：伪会话 id（doc:N）+ 没有事件，没有可跳的页
	case strings.HasPrefix(h.SessionID, "page:"):
		row.Href = "/pages/" + strings.TrimPrefix(h.SessionID, "page:")
	case strings.HasPrefix(h.SessionID, "note:"):
		// 笔记没有详情页（原文在 Title/Text 里）
	case h.Event.EventID == 0:
		// 没有事件 id 就没有「读全文」可指
	default:
		row.Href = "/sessions/" + h.SessionID
		row.FullHref = fmt.Sprintf("/sessions/%s/events/%d", h.SessionID, h.Event.EventID)
	}
	return row
}

// uiClamp 把 URL 参数夹到安全范围，并把"夹过了"写进提示（别默默改用户给的数）。
func uiClamp(v, lo, hi int, name string, notes []string) (int, []string) {
	switch {
	case v < lo:
		return lo, append(notes, fmt.Sprintf("%s 最小 %d（用 %d）", name, lo, lo))
	case v > hi:
		return hi, append(notes, fmt.Sprintf("%s 最大 %d（用 %d）", name, hi, hi))
	}
	return v, notes
}

// ---------- 小工具 ----------

// uiHref 拼列表页链接（页号 <=1 时用裸路径，避免 ?page=1 这种噪音）。
func uiHref(base string, params url.Values, page int) string {
	q := url.Values{}
	for k, v := range params {
		q[k] = v
	}
	if page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	if len(q) == 0 {
		return base
	}
	return base + "?" + q.Encode()
}

// uiInt 取查询参数里的正整数（坏值一律回 def，别让 ?page=abc 变成 500）。
func uiInt(r *http.Request, key string, def int) int {
	v := strings.TrimSpace(r.URL.Query().Get(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return def
	}
	return n
}

// writeJSON /api/* 的统一出口：与 HTML 页面同一份 view-model，只是不渲染模板。
func writeJSON(w http.ResponseWriter, v any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// trimUTF8Tail 去掉按字节截断后残留的半个字符。
//
// SQLite 侧是按 BLOB 切的（substr(CAST(text AS BLOB),1,N)），最后一个字符可能被切开；
// 直接丢给 html/template 会渲染成 U+FFFD。
func trimUTF8Tail(s string) string {
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if r != utf8.RuneError || size > 1 {
			break
		}
		s = s[:len(s)-size]
	}
	return s
}

// ---------- 写操作的确认页（M2） ----------

// errUIBadRequest 路由层的"参数不对"（handler 据此回 400）。
var errUIBadRequest = errors.New("参数不对")

// uiConfirm 写操作前的确认页：**第一步只显示，不写**。
//
// 为什么用"GET 确认页 → POST 执行"而不是一个按钮直接写：M2 的写操作会改召回可见性
// （笔记接受后就进 recall），点错了没法用键盘撤回。多一页确认是零成本，也是方案 §六
// 里写死的"写操作一律 POST + CSRF + 二次确认"。
type uiConfirm struct {
	Action  string     `json:"action"`  // accept | reject | maintain | delete-page
	Heading string     `json:"heading"` // 确认页标题（"接受笔记 #12？"）
	Detail  string     `json:"detail"`  // 会发生什么
	Effect  string     `json:"effect"`  // 不可逆/可逆的那句提醒
	PostTo  string     `json:"post_to"` // 表单提交到哪
	Back    string     `json:"back"`    // 取消回哪
	CSRF    string     `json:"-"`       // 只出现在 HTML 的 hidden 字段里
	Note    *uiNoteRow `json:"note,omitempty"`
	// Notes / IDs 批量操作：确认页列出会动到哪几条，并把 id 作为 hidden 字段带进 POST。
	Notes []uiNoteRow `json:"notes,omitempty"`
	IDs   []int64     `json:"ids,omitempty"`
	// Subject 被操作的那个东西（页的问题 / 笔记正文之外的一句话），确认页原样显示
	Subject string `json:"subject,omitempty"`
}

// noteConfirmVM 笔记接受/拒绝的确认页数据。
func (s *uiServer) noteConfirmVM(id int64, action string) (uiConfirm, error) {
	if action != "accept" && action != "reject" {
		return uiConfirm{}, fmt.Errorf("%w：action 只能是 accept 或 reject", errUIBadRequest)
	}
	notes, err := s.db.NotesByIDs([]int64{id})
	if err != nil {
		return uiConfirm{}, err
	}
	n, ok := notes[id]
	if !ok {
		return uiConfirm{}, errUINotFound
	}
	row := uiNoteRow{Note: n, When: agoText(n.UpdatedAt)}
	vm := uiConfirm{
		Action: action,
		Back:   "/notes",
		CSRF:   s.token,
		Note:   &row,
		PostTo: fmt.Sprintf("/notes/%d/%s", id, action),
	}
	if action == "accept" {
		vm.Heading = fmt.Sprintf("接受笔记 #%d？", id)
		vm.Detail = "接受后这条笔记进入召回：inject 与 recall 会把它当作「定下来的结论」用。"
		vm.Effect = "可逆：之后还能 `mnemo note reject` 或 `note edit` 改回去。"
	} else {
		vm.Heading = fmt.Sprintf("拒绝笔记 #%d？", id)
		vm.Detail = "拒绝后笔记仍留在库里（不删），但不再参与召回。"
		vm.Effect = "可逆：之后 `mnemo note accept` 还能让它回来。"
	}
	return vm, nil
}

// maintainConfirmVM 「立即维护」的确认页数据。
//
// 维护会写派生层（卡片/模板问/页标记/文档增量），但都是可重建的东西，且不会删语料。
//
// **Detail 必须只写"这一次真的会发生的事"**：维护除了索引与派生层，还可能
// ①调你配的 llm_cmd 做笔记改写（花钱、几分钟）、②到期时后台跑一次 bench eval。
// 以前确认页只写了前三步，等于把两个耗时/花钱的动作藏在"增量索引"后面 ——
// 确认页的价值就在于“点下去之前就知道会发生什么”。
func (s *uiServer) maintainConfirmVM() uiConfirm {
	steps := []string{"增量索引采集源", "重建派生层（会话卡/模板问/页标记）", "文档增量", "笔记候选"}
	// 下面两条只在**闸门都过**时才写：与 maintain 里 runRefineJob / incrementalVectors / evalDue 同一批判据。
	if tier.Usable(s.db, "note-refine") && modelcfg.Enabled(s.db, "note-refine") {
		if cmd := modelcfg.Get(s.db, "llm_cmd"); cmd != "" {
			steps = append(steps, "笔记改写（会调用你配的批处理命令，可能几分钟、可能花模型额度）")
		} else {
			steps = append(steps, "笔记改写（已开启但没配 llm_cmd，这一步会跳过）")
		}
	}
	if tier.Usable(s.db, "vector-embed") {
		if cfg := retrieve.ResolveEmbed(s.db); cfg.URL != "" && cfg.Model != "" {
			steps = append(steps, "向量增量（本机/线上 embedding，每轮限量 30 个会话）")
		}
	}
	if due := evalDue(s.db); len(due) > 0 {
		names := make([]string, 0, len(due))
		for _, f := range due {
			names = append(names, filepath.Base(f))
		}
		steps = append(steps, fmt.Sprintf("评测到期 %d 套：后台按顺序跑（%s，冻结快照上量、完了搬回，不等结果）",
			len(due), strings.Join(names, " ")))
	}
	return uiConfirm{
		Action:  "maintain",
		Heading: "立即跑一次维护？",
		Detail:  strings.Join(steps, " → ") + "。",
		Effect:  "不会删语料；同类维护同时只跑一个（拿不到锁就说\"正在跑\"）。",
		PostTo:  "/maintain",
		Back:    "/",
		CSRF:    s.token,
	}
}

// capTestVM 探活的确认页：**想清楚"会发什么"再点**。
//
// 探活是唯一一个"点了就真发网络请求"的界面动作，所以它有自己的确认页：
// embedding 写明会被请求的地址与模型名（本机 18201 还是线上），离线 LLM 写明**不发请求**只查命令。
func (s *uiServer) capTestVM(key string) (uiConfirm, error) {
	var found *modelcfg.Capability
	if err := s.withWriteDB(func(db *store.DB) error {
		for _, c := range modelcfg.Caps(db) {
			if c.Key == key {
				cp := c
				found = &cp
			}
		}
		return nil
	}); err != nil {
		return uiConfirm{}, err
	}
	if found == nil {
		return uiConfirm{}, errUINotFound
	}
	vm := uiConfirm{Action: "cap-test", Heading: "探活：" + found.Name,
		PostTo: "/model/test/" + key, Back: "/model", CSRF: s.token,
		Detail: "embedding 会真的发一次请求；离线批处理只检查命令能不能执行，不发模型请求。"}
	if found.Switch != "" && strings.TrimSpace(os.Getenv(found.Switch)) != "" {
		vm.Effect = "这个能力被环境变量 " + found.Switch + " 钉着：探活照样能跑，改开关要去动那个变量。"
	} else {
		vm.Effect = "探活只读：不改任何配置，失败也不会关掉这个能力。"
	}
	// embedding 写入会被请求的地址（"发到哪"必须写在确认页上）
	if key == "vector-embed" || key == "vector-build" {
		cfg := retrieve.ResolveEmbed(s.db)
		where := cfg.URL + " · " + cfg.Model
		if cfg.Remote() {
			where += "（线上，key 从环境变量 " + cfg.KeyEnv + " 读）"
		} else {
			where += "（本机服务）"
		}
		vm.Detail = "会向 " + where + " 发一次最轻量的请求，限时 3 秒。超时就当不可用（不会挂住页面）。"
	}
	return vm, nil
}

// runCapTest 执行探活并把结果写进 meta（成功失败都写：失败信息才是下次最想看的）。
func (s *uiServer) runCapTest(w http.ResponseWriter, r *http.Request) error {
	key := r.PathValue("key")
	if !tier.Usable(s.db, key) {
		if reason := tier.KillReason(key); reason != "" {
			return errors.New(reason)
		}
		return fmt.Errorf("%s 在当前档位（%s）不可用：mnemo init --tier pro", key, s.db.Tier())
	}
	// 界面给 3 s：浏览器不该被吊 10 秒，而"本机服务在不在"3 秒内必有结论；
	// 超时本身就等价于"不可用"（CLI 的 10 s 是给人等冷启动的，不是给页面等的）。
	ctx, cancel := context.WithTimeout(r.Context(), uiCapTestTimeout)
	defer cancel()
	var res capTestResult
	err := s.withWriteDB(func(db *store.DB) error {
		msg, perr := capPing(ctx, db, key, uiCapTestTimeout)
		res = capTestResult{At: time.Now().UnixMilli(), OK: perr == nil, Msg: msg}
		if perr != nil {
			res.Msg = tailText(perr.Error(), 200)
		}
		raw, _ := json.Marshal(res)
		return db.MetaSet(capTestMetaKey(key), string(raw))
	})
	if err != nil {
		return err
	}
	code := "cap-test-fail"
	if res.OK {
		code = "cap-test"
	}
	http.Redirect(w, r, "/model?ok="+code+"&n="+url.QueryEscape(key), http.StatusSeeOther)
	return nil
}

// uiFlash 写操作的收尾回执：`?ok=<码>&n=<条数>` → 一句人话。
//
// 码→文案只在这里翻译（别让模板自己判断），也不把任意 query 直接显示给用户。
func uiFlash(code, nStr string) string {
	n, _ := strconv.Atoi(nStr)
	switch code {
	case "accept":
		return fmt.Sprintf("已接受 %d 条笔记：现在开始参与召回", n)
	case "reject":
		return fmt.Sprintf("已拒绝 %d 条笔记：还在库里，但不参与召回", n)
	case "refine-import":
		return fmt.Sprintf("已回写 %d 条改写结果（旧版仍保留在 note_revisions 里的历史）", n)
	case "maint":
		return "已开始维护（跑完刷新总览看结果，通常几十秒）"
	case "maint-busy":
		return "另一个维护正在跑（或刚跑过），等它结束再来"
	case "cap-on":
		return fmt.Sprintf("已开启 %s（写进 meta；环境变量仍然压过它）", nStr)
	case "cap-off":
		return fmt.Sprintf("已关闭 %s", nStr)
	case "field-save":
		return fmt.Sprintf("已保存配置项 %s（环境变量仍然压过它）", nStr)
	case "page-rm":
		return "已删除这一页（成员关系与历史版本一起删了）"
	case "page-pin":
		return "已锁定这一页：模型重建不会覆盖它（再点一次解除）"
	case "page-unpin":
		return "已解除锁定：模型重建时可能覆盖正文"
	case "page-save":
		return "已保存：旧版留在 page_revisions 里（mnemo page show 能看到最新版）"
	case "bench-start":
		return "已开始跑 " + nStr + "（后台，单集通常 20–40 秒；刷新看状态）"
	case "bench-busy":
		return "已经有一个评测在跑：等它出成绩再来"
	case "bench-fail":
		return "说不清楚为什么没跑起来（差点：记下开始时间了，页面上会显示疑似失败 —— 终端手动跑一遍看原因）"
	case "cap-test":
		return "探活通过（" + nStr + "）：结果见能力表里那一行"
	case "cap-test-fail":
		return "探活失败（" + nStr + "）：原因就是上面那一行（不改配置，能力仍按开关来）"
	case "maint-stale":
		return "库比这个二进制新：不做维护（用对应版本的 mnemo 处理）"
	default:
		return ""
	}
}

// ---------- 页详情与编辑（M2） ----------

// uiPageDetail 页详情：正文 + 成员会话 + 历史版本。
type uiPageDetail struct {
	Page    uiPageRow      `json:"page"`
	Members []uiPageMember `json:"members,omitempty"`
	Revs    []uiPageRev    `json:"revisions,omitempty"`
	CSRF    string         `json:"-"` // 页面上「锁定 / 删除」两个表单要用
}

// uiPageMember 成员会话一行（只有入口，不在这里展开事件流）。
type uiPageMember struct {
	ID    string `json:"id"`
	Short string `json:"short"`
	Title string `json:"title,omitempty"`
	Date  string `json:"date,omitempty"`
}

// uiPageRev 历史版本一行（正文不给：列版本时搬 16 KB 正文没意义）。
type uiPageRev struct {
	Revision int    `json:"revision"`
	Author   string `json:"author"`
	When     string `json:"when"`
	SizeText string `json:"size_text"`
}

func (s *uiServer) pageDetailVM(id int64) (uiPageDetail, error) {
	vm := uiPageDetail{CSRF: s.token}
	p, err := s.db.PageByID(id)
	if err != nil {
		return vm, err
	}
	if p == nil {
		return vm, errUINotFound
	}
	vm.Page = uiPageRow{Page: *p, When: agoText(p.UpdatedAt), SessionsN: len(p.Sessions),
		ContentN: len(p.ContentMD)}
	for _, sid := range p.Sessions {
		title, date := sessionBrief(s.db, sid)
		vm.Members = append(vm.Members, uiPageMember{ID: sid, Short: shortSession(sid), Title: title, Date: date})
	}
	revs, err := s.db.PageRevisions(id, 20)
	if err != nil {
		return vm, err
	}
	for _, r := range revs {
		vm.Revs = append(vm.Revs, uiPageRev{Revision: r.Revision, Author: r.Author,
			When: agoText(r.CreatedAt), SizeText: humanBytes(int64(r.Bytes))})
	}
	return vm, nil
}

// uiPageEdit 编辑表单的数据（表单就是"二次确认"本身：打开 → 改 → 提交）。
//
// 两个坑写在 Effect 里给用户看：留空的字段**不会改**（store 的 patch 语义：
// 空串 = 不改），要删一整页用 `mnemo page rm`。
type uiPageEdit struct {
	Page uiPageRow `json:"page"`
	// Rev 打开编辑时读到的版本号：随表单一起提交，保存时比对（乐观并发）。
	// 不比对就等于"后保存的静默覆盖先保存的"，而页正文是 16 KB 的长期资产，丢了看不出来。
	Rev      int    `json:"rev"`
	PostTo   string `json:"post_to"`
	Back     string `json:"back"`
	CSRF     string `json:"-"`
	MaxBytes int    `json:"max_bytes"`
	Rule     string `json:"rule"`
}

func (s *uiServer) pageEditVM(id int64) (uiPageEdit, error) {
	p, err := s.db.PageByID(id)
	if err != nil {
		return uiPageEdit{}, err
	}
	if p == nil {
		return uiPageEdit{}, errUINotFound
	}
	return uiPageEdit{
		Page: uiPageRow{Page: *p, When: agoText(p.UpdatedAt), SessionsN: len(p.Sessions),
			ContentN: len(p.ContentMD)},
		Rev:      p.Revision,
		PostTo:   fmt.Sprintf("/pages/%d/edit", id),
		Back:     fmt.Sprintf("/pages/%d", id),
		CSRF:     s.token,
		MaxBytes: store.PageMaxBytes,
		Rule: "问题和正文不能留空；关键词留空 = 不改（与 `mnemo page edit` 同一条规则）。" +
			"保存会 +1 个版本，旧版留在 page_revisions 里。",
	}, nil
}

// ---------- 页的历史版本与保存冲突（M4） ----------

// uiPageRevs 一页的历史版本列表。
//
// 每行带"与当前版差几行"：这是唯一能在**不看正文**的情况下判断"这版值不值得点开"的数字。
type uiPageRevs struct {
	Page uiPageRow      `json:"page"`
	Rows []uiPageRevRow `json:"rows"`
	Back string         `json:"back"`
	Note string         `json:"note,omitempty"`
}

// uiPageRevRow 一行历史版本 + 它跟当前版的差异规模。
type uiPageRevRow struct {
	uiPageRev
	Add       int    `json:"add,omitempty"`
	Del       int    `json:"del,omitempty"`
	DiffHref  string `json:"diff_href"`
	SameAsNow bool   `json:"same_as_now,omitempty"`
}

// uiPageRevView 某一版正文 + 它与当前版的 diff。
type uiPageRevView struct {
	Page    uiPageRow    `json:"page"`
	Rev     uiPageRev    `json:"rev"`
	Content string       `json:"content"`
	Diff    []uiDiffLine `json:"diff"`
	Add     int          `json:"add"`
	Del     int          `json:"del"`
	Back    string       `json:"back"`
	Side    string       `json:"side"` // "old" / "new"：diff 左边是哪一版
}

func (s *uiServer) pageRevsVM(id int64) (uiPageRevs, error) {
	vm := uiPageRevs{Back: fmt.Sprintf("/pages/%d", id)}
	p, err := s.db.PageByID(id)
	if err != nil {
		return vm, err
	}
	if p == nil {
		return vm, errUINotFound
	}
	vm.Page = uiPageRow{Page: *p, When: agoText(p.UpdatedAt), SessionsN: len(p.Sessions), ContentN: len(p.ContentMD)}
	revs, err := s.db.PageRevisions(id, 50)
	if err != nil {
		return vm, err
	}
	for _, r := range revs {
		row := uiPageRevRow{
			uiPageRev: uiPageRev{Revision: r.Revision, Author: r.Author, When: agoText(r.CreatedAt),
				SizeText: humanBytes(int64(r.Bytes))},
			DiffHref: fmt.Sprintf("/pages/%d/revisions/%d", id, r.Revision),
		}
		if c, ok, err := s.db.PageRevisionContent(id, r.Revision); err == nil && ok {
			d := lineDiff(c.ContentMD, p.ContentMD)
			row.Add, row.Del = diffStat(d)
			row.SameAsNow = row.Add == 0 && row.Del == 0
		}
		vm.Rows = append(vm.Rows, row)
	}
	if len(vm.Rows) == 0 {
		vm.Note = "这一页还没有历史版本：每次保存（含锁定/解锁）都会 +1 版并留档，所以「没有历史」通常意味着「从建出来就没改过」。"
	}
	return vm, nil
}

func (s *uiServer) pageRevVM(id int64, revision int) (uiPageRevView, error) {
	p, err := s.db.PageByID(id)
	if err != nil {
		return uiPageRevView{}, err
	}
	if p == nil {
		return uiPageRevView{}, errUINotFound
	}
	c, ok, err := s.db.PageRevisionContent(id, revision)
	if err != nil {
		return uiPageRevView{}, err
	}
	if !ok {
		return uiPageRevView{}, errUINotFound
	}
	d := lineDiff(c.ContentMD, p.ContentMD)
	add, del := diffStat(d)
	return uiPageRevView{
		Page:    uiPageRow{Page: *p, When: agoText(p.UpdatedAt), SessionsN: len(p.Sessions), ContentN: len(p.ContentMD)},
		Rev:     uiPageRev{Revision: c.Revision, Author: c.Author, When: agoText(c.CreatedAt), SizeText: humanBytes(int64(len(c.ContentMD)))},
		Content: c.ContentMD,
		Diff:    d,
		Add:     add,
		Del:     del,
		Back:    fmt.Sprintf("/pages/%d/revisions", id),
		Side:    fmt.Sprintf("rev %d", c.Revision),
	}, nil
}

// uiPageConflict 保存冲突页（乐观并发没对上时的落点）。
//
// 为什么不"先写再说"：页正文是长期资产，两个标签页同时改时后保存的那个会静默覆盖前一个。
// 冲突页不提供"强制覆盖"按钮 —— 那是把丢数据的决定做成一个按钮；只给差异与重编辑入口。
type uiPageConflict struct {
	Heading  string       `json:"heading"`
	Detail   string       `json:"detail"`
	Diff     []uiDiffLine `json:"diff"`
	Add      int          `json:"add"`
	Del      int          `json:"del"`
	EditHref string       `json:"edit_href"`
	ViewHref string       `json:"view_href"`
	Back     string       `json:"back"`
}

// ---------- 笔记编辑（M4） ----------

// uiNoteEdit 一条笔记的编辑表单。
//
// 笔记没有 revision 列（它是"一句话"，历史价值低），所以乐观并发用 updated_at 当版本号：
// 打开时的 updated_at 随表单提交，保存时比对；对不上就说明这中间有人改过。
type uiNoteEdit struct {
	Note   store.Note `json:"note"`
	When   string     `json:"when"`
	PostTo string     `json:"post_to"`
	Back   string     `json:"back"`
	CSRF   string     `json:"-"`
	Kinds  []string   `json:"kinds"`
	States []string   `json:"states"`
	// Conflict 渲染的是"这条笔记刚被改过"的冲突视图（不是表单提交后的成功回执）。
	Conflict bool `json:"conflict,omitempty"`
	// Diff 改写前后的词级差异（note refine 留下的 prev_text）；没有改写就是空。
	DiffBefore string `json:"diff_before,omitempty"`
	DiffAfter  string `json:"diff_after,omitempty"`
	MaxBytes   int    `json:"max_bytes"`
}

func (s *uiServer) noteEditVM(id int64) (uiNoteEdit, error) {
	notes, err := s.db.NotesByIDs([]int64{id})
	if err != nil {
		return uiNoteEdit{}, err
	}
	n, ok := notes[id]
	if !ok {
		return uiNoteEdit{}, errUINotFound
	}
	vm := uiNoteEdit{
		Note: n, When: agoText(n.UpdatedAt),
		PostTo: fmt.Sprintf("/notes/%d/edit", id),
		Back:   "/notes",
		CSRF:   s.token,
		Kinds:  store.NoteKinds, States: store.NoteStates,
		MaxBytes: store.NoteMaxBytes,
	}
	if strings.TrimSpace(n.PrevText) != "" {
		vm.DiffBefore, vm.DiffAfter = diffText(n.PrevText, n.Text)
	}
	return vm, nil
}

// ---------- 模型与能力（M2） ----------

// uiModel 模型与能力页：每个"要模型"的开关 + 配置项。
//
// 结构与 `mnemo config dump` 的 capabilities/config 同源（capView + modelcfg.Field），
// 所以界面上看到的开关/缺配置，与 CLI、/api/overview 完全一致。
type uiModel struct {
	Tier    string    `json:"tier"`
	Caps    []uiCap   `json:"capabilities"`
	Fields  []uiField `json:"config"`
	CSRF    string    `json:"-"`
	EnvTips []string  `json:"env_tips,omitempty"` // 被环境变量钉死的项（界面上改不动）
}

// uiCap 一个能力 + 它的开关表单要贴到哪。
type uiCap struct {
	capView
	PostTo string `json:"-"`
	// EnvLocked 该能力被环境变量开关钉死（MNEMO_VECTOR 之类）：
	// 这种情况下 meta 里的开关读都读不到，界面必须说清楚，不能给一个"点了没用"的按钮。
	EnvLocked bool   `json:"env_locked"`
	EnvName   string `json:"env_name,omitempty"`
	// KillEnv 被能力总开关（MNEMO_CAP_<KEY>=0）关掉时的环境变量名；非空 = 被总开关关掉。
	KillEnv string `json:"kill_env,omitempty"`

	// CanTest 需要模型的能力才有探活（不走模型的没有"连不连得上"这回事）。
	CanTest  bool   `json:"can_test"`
	TestTo   string `json:"-"`
	HasTest  bool   `json:"has_test,omitempty"`
	TestOK   bool   `json:"test_ok,omitempty"`
	TestWhen string `json:"test_when,omitempty"` // "3 分钟前"
	TestMsg  string `json:"test_msg,omitempty"`  // 上次探活的原话（成功说明或错误尾部）
}

// capTestResult 一次探活的结果（存 meta，`ui_cap_test_<key>`）。
//
// 为什么存 meta 而不是塞进 URL：错误信息里有地址/异常原文，回显任意 query 是 M2 就定死不做的事。
// 为什么存库而不是存内存：界面重启（改端口、重编二进制）之后"上次探活怎么了"仍然有用。
type capTestResult struct {
	At  int64  `json:"at"`
	OK  bool   `json:"ok"`
	Msg string `json:"msg"`
}

// capTestMetaKey 探活结果的 meta 键。
func capTestMetaKey(key string) string { return "ui_cap_test_" + key }

// loadCapTest 读某个能力的上次探活结果（没有就返回零值）。
func loadCapTest(db *store.DB, key string) capTestResult {
	var r capTestResult
	raw, err := db.MetaGet(capTestMetaKey(key))
	if err != nil || raw == "" {
		return r
	}
	_ = json.Unmarshal([]byte(raw), &r)
	return r
}

// uiField 一个配置项 + 它的保存表单。
type uiField struct {
	modelcfg.Field
	Editable bool `json:"editable"` // secret 项不给输入框（只显示变量名）
}

func (s *uiServer) modelVM() (uiModel, error) {
	vm := uiModel{CSRF: s.token}
	t := tier.Resolve(s.db.Tier())
	vm.Tier = string(t)
	fields := modelcfg.Fields(s.db)
	val := map[string]string{}
	for _, f := range fields {
		val[f.Key] = f.Value
	}
	for _, mc := range modelcfg.Caps(s.db) {
		v := capView{
			Key: mc.Key, Name: mc.Name, Kind: mc.Kind, Note: mc.Note,
			Enabled: mc.Enabled, NeedsModel: mc.Kind == "model" || mc.Kind == "model-offline",
			Available: tier.Allows(t, mc.Key), Killed: tier.Killed(mc.Key), Fields: mc.Fields,
		}
		for _, fk := range mc.Fields {
			if val[fk] == "" {
				v.Missing = append(v.Missing, fk)
			}
		}
		c := uiCap{capView: v, PostTo: "/model/cap/" + mc.Key,
			CanTest: v.NeedsModel && v.Available, TestTo: "/model/test/" + mc.Key + "/confirm"}
		if v.Killed {
			c.KillEnv = tier.KillSwitchEnv(mc.Key)
		}
		if r := loadCapTest(s.db, mc.Key); r.At > 0 {
			c.HasTest, c.TestOK, c.TestMsg = true, r.OK, r.Msg
			c.TestWhen = agoText(r.At)
		}
		if mc.Switch != "" && strings.TrimSpace(os.Getenv(mc.Switch)) != "" {
			c.EnvLocked, c.EnvName = true, mc.Switch
			vm.EnvTips = append(vm.EnvTips, fmt.Sprintf("%s 被环境变量 %s 钉着（界面上改 meta 不生效）", mc.Key, mc.Switch))
		}
		vm.Caps = append(vm.Caps, c)
	}
	for _, f := range fields {
		fv := uiField{Field: f, Editable: !f.Secret}
		if f.Secret && f.Value != "" {
			fv.Value = "变量名：" + f.Value // 值永不回显：secret 项只存"key 放在哪个环境变量"
		}
		vm.Fields = append(vm.Fields, fv)
	}
	return vm, nil
}

// modelToggle 开/关一个能力（写 meta cap_<key>）。
func (s *uiServer) modelToggle(w http.ResponseWriter, r *http.Request) error {
	key := r.PathValue("key")
	on := r.PostFormValue("state") == "on"
	// 先校验：这个 key 是不是真能力、档位允不允许、有没有被环境变量钉死
	var caps []modelcfg.Capability
	if err := s.withWriteDB(func(db *store.DB) error {
		caps = modelcfg.Caps(db)
		return nil
	}); err != nil {
		return err
	}
	var found *modelcfg.Capability
	for i := range caps {
		if caps[i].Key == key {
			found = &caps[i]
		}
	}
	if found == nil {
		return fmt.Errorf("%q 不是已知能力", key)
	}
	if !tier.Usable(s.db, key) {
		if reason := tier.KillReason(key); reason != "" {
			return errors.New(reason)
		}
		return fmt.Errorf("%s 在当前档位（%s）不可用：mnemo init --tier pro", key, s.db.Tier())
	}
	if found.Switch != "" && strings.TrimSpace(os.Getenv(found.Switch)) != "" {
		return fmt.Errorf("%s 被环境变量 %s 钉着，界面改不了（改环境变量或 unset 它）", key, found.Switch)
	}
	if err := s.withWriteDB(func(db *store.DB) error {
		return modelcfg.SetEnabled(db, key, on)
	}); err != nil {
		return err
	}
	code := "cap-off"
	if on {
		code = "cap-on"
	}
	http.Redirect(w, r, "/model?ok="+code+"&n="+url.QueryEscape(key), http.StatusSeeOther)
	return nil
}

// modelSetField 保存一个配置项（secret 项只允许改变量名，且不显示原值）。
func (s *uiServer) modelSetField(w http.ResponseWriter, r *http.Request) error {
	key := strings.TrimSpace(r.PostFormValue("key"))
	value := strings.TrimSpace(r.PostFormValue("value"))
	if !modelcfg.ValidKey(key) {
		return fmt.Errorf("未知配置项 %q（可用：%s）", key, strings.Join(modelcfg.Keys(), ", "))
	}
	if len(value) > 1024 {
		return errors.New("值太长（>1024 字节）：这里只放下地址/模型名/变量名")
	}
	if err := s.withWriteDB(func(db *store.DB) error {
		return modelcfg.Set(db, key, value)
	}); err != nil {
		return err
	}
	http.Redirect(w, r, "/model?ok=field-save&n="+url.QueryEscape(key), http.StatusSeeOther)
	return nil
}

// pageDeleteVM 删页的确认页（比笔记那两条更重：会带走成员关系与全部历史版本）。
func (s *uiServer) pageDeleteVM(id int64) (uiConfirm, error) {
	p, err := s.db.PageByID(id)
	if err != nil {
		return uiConfirm{}, err
	}
	if p == nil {
		return uiConfirm{}, errUINotFound
	}
	return uiConfirm{
		Action:  "delete-page",
		Heading: fmt.Sprintf("删除页 #%d？", id),
		Detail:  "会删掉这一页、它的成员关系（page_sessions）和全部历史版本（page_revisions）。会话本身不动。",
		Effect:  "不可逆：没有回收站。只想改内容就用「编辑这一页」；要留底先 `mnemo page show` 复制出来。",
		Subject: p.Question,
		PostTo:  fmt.Sprintf("/pages/%d/delete", id),
		Back:    fmt.Sprintf("/pages/%d", id),
		CSRF:    s.token,
	}, nil
}

// notesBatchConfirmVM 批量接受/拒绝的确认页。
//
// 为什么要有批量：自动抽取每天能落十几条 provisional（机器定档，权重减半），
// 逐条点两次（确认页 + 提交）等于没人会做 —— 积压就是这么来的。
// 仍然保留两步：确认页把这些条的**正文**列出来，避免"点一下动了 20 条"。
func (s *uiServer) notesBatchConfirmVM(ids []int64, action string) (uiConfirm, error) {
	if action != "accept" && action != "reject" {
		return uiConfirm{}, fmt.Errorf("%w：action 只能是 accept 或 reject", errUIBadRequest)
	}
	if len(ids) == 0 {
		return uiConfirm{}, fmt.Errorf("%w：没有选中任何笔记", errUIBadRequest)
	}
	if len(ids) > uiNotesBatchMax {
		return uiConfirm{}, fmt.Errorf("%w：一次最多 %d 条（选中的是 %d 条）", errUIBadRequest, uiNotesBatchMax, len(ids))
	}
	notes, err := s.db.NotesByIDs(ids)
	if err != nil {
		return uiConfirm{}, err
	}
	rows := make([]uiNoteRow, 0, len(ids))
	for _, id := range ids { // 按传入顺序，方便对着列表核对
		if n, ok := notes[id]; ok {
			rows = append(rows, uiNoteRow{Note: n, When: agoText(n.UpdatedAt)})
		}
	}
	if len(rows) == 0 {
		return uiConfirm{}, errUINotFound
	}
	vm := uiConfirm{
		Action: action,
		Back:   "/notes",
		CSRF:   s.token,
		Notes:  rows,
		IDs:    ids,
		PostTo: "/notes/batch/" + action,
	}
	if action == "accept" {
		vm.Heading = fmt.Sprintf("接受这 %d 条笔记？", len(rows))
		vm.Detail = "接受后它们进入召回（权重 1.0，inject 与 recall 都会当「定下来的结论」用）。"
		vm.Effect = "可逆：之后还能逐条拒绝或编辑。自动定档的（带 auto 标记）建议扫一眼再接受。"
	} else {
		vm.Heading = fmt.Sprintf("拒绝这 %d 条笔记？", len(rows))
		vm.Detail = "拒绝后笔记仍留在库里（不删），但不再参与召回。"
		vm.Effect = "可逆：之后 `mnemo note accept` 还能让它们回来。"
	}
	return vm, nil
}

// uiNotesBatchMax 一次批量操作的上限（防止手滑选中几百条）。
const uiNotesBatchMax = 50
