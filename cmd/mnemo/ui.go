package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// 可视化界面 M1（只读）：`mnemo ui` 起一个只绑回环地址的本地 Web 界面。
//
// 为什么不引 Node/Vue（方案 §五 已否决）：记忆库是本机私有数据，形态要能跟 CLI 一起
// 单二进制分发、按需起停、直接调 Go 内部函数。任何"界面一套逻辑、CLI 一套逻辑"的分叉
// 最后都会变成"界面显示已开启、实际没生效"这类查不出来的 bug —— 所以这里的 handler
// 只做"取 view-model → 渲染"，检索/排序/权重/状态机全在 internal/*（见 ui_view.go）。
//
// 安全边界（M1 只有 GET）：
//   - 只监听回环地址（--addr 非回环直接拒绝）；
//   - 校验 Host 头（DNS rebinding：浏览器里别处的页面会把域名当 Host 打本地端口）；
//   - CSP default-src 'self'，不引任何 CDN；
//   - POST/PUT/DELETE 一律 405（路由用方法限定的 pattern，未知方法走 mux 的 405）。
const (
	// uiDefaultAddr 默认监听地址。端口选在常见本地面板（18300）之外，避免撞端口。
	uiDefaultAddr = "127.0.0.1:18400"
	// uiCSP 页面策略：不内联脚本/样式、不外链，全部走 /static/ 里的 embed 资源。
	uiCSP = "default-src 'self'"
)

// 静态资源随二进制走（go:embed 的路径**相对本文件**，不能越出包目录）：
// 所以模板和样式放在 cmd/mnemo/ui/ 下，而不是仓库根新建一个 ui/。
//
//go:embed ui/templates/*.html
var uiTemplateFS embed.FS

//go:embed ui/static/*
var uiStaticFS embed.FS

func uiCmd() *cobra.Command {
	var (
		dbPath  string
		addr    string
		open    bool
		tierStr string
		docTail string
	)
	c := &cobra.Command{
		Use:   "ui",
		Short: "本地图形界面（默认 http://127.0.0.1:18400/）",
		Long: `起一个本地图形界面：总览 / 会话浏览 / 笔记 / 页 / 卡 / 文档。

读为主。写操作全部是「GET 确认页 → POST + CSRF」两步：接受/拒绝待定笔记（单条/批量）、
编辑笔记与页、锁定/删除页、模型能力开关与配置项、立即跑一次维护、导入笔记改写结果。
界面上**不发任何模型请求**：embedding 探活要确认页，笔记改写只做“导出 JSONL / 传回结果”
（改写本身交给你的离线批处理）。

内部页面还有「召回调试台」（/recall）：问一句看每一路交了多少候选、谁排到前面；
它的档位/文档尾部是**进程级**的，用 --tier / --doc-tail 在起服务时钉住。
「评测趋势」（/trend）：落库成绩 + hit@1 走势，过期判定与 mnemo doctor 同一份口径；
界面**不跑评测**（长任务），只给可复制的命令。

只绑回环地址，不对外提供任何接口；数据来自同一个库，逻辑全部复用 CLI 的实现。

例：
  mnemo ui                       # 打开 http://127.0.0.1:18400/
  mnemo ui --open                # 起服务并拉起浏览器
  mnemo ui --addr 127.0.0.1:18500
  mnemo ui --tier base --addr 127.0.0.1:18401   # 同库对照 base 档召回
  mnemo ui --tier pro --doc-tail off`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkUIAddr(addr); err != nil {
				return err
			}
			// --tier / --doc-tail 在起服务前钉一次环境变量（见 pinUIEnv 的注释）。
			if err := pinUIEnv(tierStr, docTail); err != nil {
				return err
			}
			// 只读入口：openDBReadOnly 同款语义——库不存在要报错，别顺手建空库。
			db, err := store.OpenRead(dbPath)
			if err != nil {
				return fmt.Errorf("打开库 %s: %w（先 mnemo setup，或用 --db 指定）", dbPath, err)
			}
			defer db.Close()

			srv, err := newUIServer(db)
			if err != nil {
				return err
			}
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return fmt.Errorf("监听 %s: %w", addr, err)
			}
			url := "http://" + ln.Addr().String() + "/"
			fmt.Fprintf(cmd.OutOrStdout(), "图形界面：%s（Ctrl-C 停止）\n", url)
			if open {
				if err := openURL(url); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "拉不起浏览器：%v（手动打开上面的地址）\n", err)
				}
			}

			httpSrv := &http.Server{Handler: srv.routes(), ReadHeaderTimeout: 5 * time.Second}
			// Ctrl-C 只关监听、等正在写的响应落地，别把半页 HTML 甩给浏览器。
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()
			go func() {
				<-ctx.Done()
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_ = httpSrv.Shutdown(shutdownCtx)
			}()
			if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&addr, "addr", uiDefaultAddr, "监听地址（必须是回环地址）")
	f.BoolVar(&open, "open", false, "起来后顺手用系统默认浏览器打开")
	f.StringVar(&tierStr, "tier", "", "把界面进程的档位钉成 base/pro（空 = 按库 meta；影响召回与能力显示）")
	f.StringVar(&docTail, "doc-tail", "", "文档尾部参考 on/off（空 = 跟随环境变量与库里是否有文档索引）")
	return c
}

// pinUIEnv 把 --tier / --doc-tail 钉成**进程环境变量**，只在起服务前调一次。
//
// 为什么不用请求参数：档位与文档尾部在 internal/retrieve 里本来就是读环境变量决定的
// （与 CLI 同一条路）。想在请求里切档 → 每次请求都要 os.Setenv，而那是进程全局写：
// 界面是并发服务的，两个标签页同时查会互相串档位。
// 起服务时钉一次，进程内恒定，理由与 CLI 的 MNEMO_TIER 完全一样（临时覆盖不改库）。
// 要并排对照就起两个：`mnemo ui --tier base --addr 127.0.0.1:18401`。
func pinUIEnv(tierStr, docTail string) error {
	if s := strings.TrimSpace(tierStr); s != "" {
		t, err := tier.Parse(s)
		if err != nil {
			return fmt.Errorf("--tier: %w", err)
		}
		if err := os.Setenv("MNEMO_TIER", string(t)); err != nil {
			return fmt.Errorf("设置 MNEMO_TIER: %w", err)
		}
	}
	switch strings.ToLower(strings.TrimSpace(docTail)) {
	case "":
	case "on", "1", "true":
		if err := os.Setenv("MNEMO_DOC_TAIL", "1"); err != nil {
			return fmt.Errorf("设置 MNEMO_DOC_TAIL: %w", err)
		}
	case "off", "0", "false":
		if err := os.Setenv("MNEMO_DOC_TAIL", "0"); err != nil {
			return fmt.Errorf("设置 MNEMO_DOC_TAIL: %w", err)
		}
	default:
		return fmt.Errorf("--doc-tail 只能是 on/off（拿到 %q）", docTail)
	}
	return nil
}

// checkUIAddr 只放行回环地址。
//
// 为什么硬拒 0.0.0.0：记忆库里是全部会话原文、笔记、私有配置；绑到全网卡等于把它们
// 挂在局域网上（同宿主的 Host 校验拦不住直连 IP 的访问）。要远程看就自己起隧道。
func checkUIAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--addr 要写成 host:port（例 %s）: %w", uiDefaultAddr, err)
	}
	if port == "" {
		return fmt.Errorf("--addr 缺端口（例 %s）", uiDefaultAddr)
	}
	if strings.TrimSpace(host) == "" {
		return errors.New("--addr 必须显式写回环地址（0.0.0.0 会把私有记忆暴露到局域网）")
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return fmt.Errorf("--addr 的主机 %q 不是 IP（只接受 127.0.0.1 / ::1 / localhost）", host)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("--addr %s 不是回环地址：界面只绑本机（用 127.0.0.1 或 ::1）", addr)
	}
	return nil
}

// loopbackHost 校验 Host 头里的主机名是不是本机回环。
//
// 端口不比对：浏览器会带上真实端口，而 rebinding 攻击的特征是"Host 是个公网域名"，
// 卡住名字就够了（端口对比反而会在 --addr 用 :0 时自己人拦自己人）。
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// openURL 用系统默认浏览器打开地址（三个平台各一条，不引依赖）。
func openURL(url string) error {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", url)
	case "windows":
		c = exec.Command("cmd", "/c", "start", "", url)
	default:
		c = exec.Command("xdg-open", url)
	}
	return c.Start()
}

// uiServer 一个只读界面实例：一套 embed 模板 + 一个只读库连接。
//
// 模板按页成组解析（base + 该页的 content），这样每页自己的 "content" 定义互不打架，
// 也不可能渲染出"别的页的块"。
type uiServer struct {
	db *store.DB
	// dbPath 给体检用：doctorReport 的幽灵库检查要拿到"这次体检的是哪个库"。
	dbPath string
	// token 是本进程的 CSRF token：M2 的写操作必须带上它（表单 hidden 字段）。
	// 不落盘、不打印：进程一重启就换，旧页面上的按钮自然失效（刷新一下就拿到新的）。
	token    string
	tmpl     map[string]*template.Template
	staticFS fs.FS
	// health 缓存：总览页的健康摘要要跑一遍全部体检项（41 项、约 0.35 s），
	// 而体检结论 10 秒内不会变 —— 不加缓存的话每次刷新总览都在白跑一遍医生。
	healthMu  sync.Mutex
	healthAt  time.Time
	healthVal uiHealth
	healthSet bool
}

// uiHealthTTL 健康摘要的缓存时长。
//
// 取 10 s 而不是更长：用户点完「立即维护」回来刷新，最多等 10 秒就能看到新结论；
// 写操作会主动把缓存打掉（见 invalidateHealth），所以实际很少撞上这个延迟。
const uiHealthTTL = 10 * time.Second

// uiPageNames 页面集合：key 同时是模板文件名、渲染名和导航高亮名。
var uiPageNames = []string{"overview", "sessions", "session", "notes", "noteedit", "pages", "page",
	"pageedit", "pageconflict", "pagerevs", "pagerev", "cards", "facts", "docs", "timeline", "recall", "trend",
	"model", "confirm"}

func newUIServer(db *store.DB) (*uiServer, error) {
	tmpl, err := parseUIPages()
	if err != nil {
		return nil, err
	}
	staticFS, err := fs.Sub(uiStaticFS, "ui/static")
	if err != nil {
		return nil, err
	}
	token, err := newUIToken()
	if err != nil {
		return nil, err
	}
	return &uiServer{db: db, dbPath: db.Path(), token: token, tmpl: tmpl, staticFS: staticFS}, nil
}

// parseUIPages 按页成组解析模板（base + 该页的 content），每页一套互不干扰。
func parseUIPages() (map[string]*template.Template, error) {
	tmpl := make(map[string]*template.Template, len(uiPageNames))
	for _, name := range uiPageNames {
		t, err := template.ParseFS(uiTemplateFS, "ui/templates/base.html", "ui/templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("解析模板 %s: %w", name, err)
		}
		tmpl[name] = t
	}
	return tmpl, nil
}

// checkUI 给体检用：模板能解析、静态资源在。
//
// GUI 的失败模式只有这一种（模板/资源是 embed 进二进制的，坏了就是构建坏了）；
// 起不起服务是运行时的事，不是库的问题 —— 所以体检只报"可用"，不因此判问题。
func checkUI() error {
	if _, err := parseUIPages(); err != nil {
		return err
	}
	staticFS, err := fs.Sub(uiStaticFS, "ui/static")
	if err != nil {
		return err
	}
	for _, name := range []string{"app.css", "app.js"} {
		if _, err := fs.Stat(staticFS, name); err != nil {
			return fmt.Errorf("静态资源 %s: %w", name, err)
		}
	}
	return nil
}

// uiPage 所有页面模板的顶层数据。
//
// 模板只读字段、不做业务判断（算分数/拼 SQL 一律在 Go 侧，见 ui_view.go）：
// Nav 只驱动导航高亮，Data 是各页自己的 view-model。
type uiPage struct {
	Title string
	Nav   string
	Data  any
	// Flash 写操作后的回执（303 回列表页时给的 `?ok=<码>`，在人话翻译里对表）。
	Flash string
	// AutoRefresh 秒数 >0 时页面自己定时刷新（`<meta http-equiv="refresh">`）。
	// 只给"跑着长任务"的页面用（现在只有 /trend 在评测进行中）：不引 JS 轮询，
	// 也不需要用户手动点刷新才能看到进展。
	AutoRefresh int
}

func (s *uiServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(s.staticFS)))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.overviewVM()
		if err != nil {
			http.Error(w, "读总览失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.render(w, r, "overview", "总览", vm)
	})
	mux.HandleFunc("GET /sessions", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.sessionsVM(uiInt(r, "page", 1), r.URL.Query().Get("q"), r.URL.Query().Get("project"))
		if err != nil {
			http.Error(w, "读会话列表失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.render(w, r, "sessions", "会话", vm)
	})
	mux.HandleFunc("GET /sessions/{id}", s.sessionDetail)
	mux.HandleFunc("GET /notes", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		vm, err := s.notesVM(q.Get("kind"), q.Get("state"), q.Get("project"))
		if err != nil {
			http.Error(w, "读笔记失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.render(w, r, "notes", "笔记", vm)
	})
	mux.HandleFunc("GET /recall", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.recallVM(r)
		if err != nil {
			http.Error(w, "召回失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.render(w, r, "recall", "召回调试台", vm)
	})
	mux.HandleFunc("GET /trend", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.trendVM()
		if err != nil {
			http.Error(w, "读评测趋势失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		// 评测正在跑就每 15 秒自己刷新一次（单集 20–40 s，15 s 既不刷屏也能看到变化）
		refresh := 0
		if vm.BenchKind == "running" {
			refresh = uiBenchRefreshSeconds
		}
		s.renderAuto(w, r, "trend", "评测趋势", vm, refresh)
	})
	// 跑一次评测：白名单（basename）+ 确认页；POST 只拉起后台子进程，不等结果。
	mux.HandleFunc("GET /trend/run/confirm", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.benchRunConfirmVM(r.URL.Query().Get("set"))
		switch {
		case errors.Is(err, errUINotFound):
			http.Error(w, "这套集不在白名单里（只有 "+uiBenchSetDir+"/*.jsonl 可跑）", http.StatusNotFound)
		case err != nil:
			http.Error(w, "读套集失败: "+err.Error(), http.StatusInternalServerError)
		default:
			s.render(w, r, "confirm", vm.Heading, vm)
		}
	})
	mux.HandleFunc("POST /trend/run", s.writePOST(s.runBench))
	mux.HandleFunc("GET /model", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.modelVM()
		if err != nil {
			http.Error(w, "读模型配置失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.render(w, r, "model", "模型与能力", vm)
	})
	mux.HandleFunc("POST /model/cap/{key}", s.writePOST(s.modelToggle))
	// 探活：唯一一个"点下去就真发网络请求"的界面动作 —— 确认页写明发到哪，POST 限时 3 s。
	mux.HandleFunc("GET /model/test/{key}/confirm", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.capTestVM(r.PathValue("key"))
		switch {
		case errors.Is(err, errUINotFound):
			http.Error(w, "没有这个能力（mnemo model ls 看列表）", http.StatusNotFound)
		case err != nil:
			http.Error(w, "读能力失败: "+err.Error(), http.StatusInternalServerError)
		default:
			s.render(w, r, "confirm", vm.Heading, vm)
		}
	})
	mux.HandleFunc("POST /model/test/{key}", s.writePOST(s.runCapTest))
	mux.HandleFunc("POST /model/set", s.writePOST(s.modelSetField))

	mux.HandleFunc("GET /pages/{id}", s.pageDetail)
	mux.HandleFunc("GET /pages/{id}/delete", s.pageDeleteConfirm)
	mux.HandleFunc("POST /pages/{id}/delete", s.writePOST(s.pageDelete))
	mux.HandleFunc("POST /pages/{id}/pin", s.writePOST(s.pagePin))
	mux.HandleFunc("GET /pages/{id}/edit", s.pageEditForm)
	// 历史版本与 diff（M4）：列表给"跟现在差几行"，单版给"那一版正文 + 与当前版的 diff"。
	mux.HandleFunc("GET /pages/{id}/revisions", s.pageRevs)
	mux.HandleFunc("GET /pages/{id}/revisions/{rev}", s.pageRev)
	mux.HandleFunc("POST /pages/{id}/edit", s.writePOST(s.pageSave))
	// 笔记编辑（M4）：正文/kind/state/project 四项，乐观并发用 updated_at 当版本号。
	mux.HandleFunc("GET /notes/{id}/edit", s.noteEditForm)
	mux.HandleFunc("POST /notes/{id}/edit", s.writePOST(s.noteSave))
	mux.HandleFunc("GET /pages", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.pagesVM(r.URL.Query().Get("project"))
		if err != nil {
			http.Error(w, "读页失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.render(w, r, "pages", "页", vm)
	})
	mux.HandleFunc("GET /cards", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.cardsVM(r.URL.Query().Get("project"))
		if err != nil {
			http.Error(w, "读会话卡失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.render(w, r, "cards", "会话卡", vm)
	})
	mux.HandleFunc("GET /facts", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.factsVM(r.URL.Query().Get("project"), r.URL.Query().Get("all") == "1")
		if err != nil {
			http.Error(w, "读事实层失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.render(w, r, "facts", "事实", vm)
	})
	mux.HandleFunc("GET /timeline", s.timelinePage)
	mux.HandleFunc("GET /docs", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.docsVM(r.URL.Query().Get("root"))
		if err != nil {
			http.Error(w, "读文档索引失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.render(w, r, "docs", "文档", vm)
	})
	// ---- M2 写操作：全部「GET 确认页 → POST 执行」+ CSRF，没有一次点击就落库的路径 ----
	mux.HandleFunc("GET /notes/{id}/confirm", s.noteConfirm)
	mux.HandleFunc("POST /notes/{id}/accept", s.writePOST(func(w http.ResponseWriter, r *http.Request) error {
		return s.setNoteState(w, r, "accept")
	}))
	mux.HandleFunc("POST /notes/{id}/reject", s.writePOST(func(w http.ResponseWriter, r *http.Request) error {
		return s.setNoteState(w, r, "reject")
	}))
	mux.HandleFunc("GET /notes/batch/confirm", s.notesBatchConfirm)
	mux.HandleFunc("POST /notes/batch/accept", s.writePOST(func(w http.ResponseWriter, r *http.Request) error {
		return s.setNotesStateBatch(w, r, "accept")
	}))
	mux.HandleFunc("POST /notes/batch/reject", s.writePOST(func(w http.ResponseWriter, r *http.Request) error {
		return s.setNotesStateBatch(w, r, "reject")
	}))
	// 笔记改写（pro 档离线两段式）：界面只负责"拿一份 JSONL 出去 / 把改写结果传回来"，
	// **mnemo 自己永远不发模型请求** —— 与 `note refine --export/--import` 同一套取数与回写。
	mux.HandleFunc("GET /notes/refine/export", s.noteRefineExport)
	mux.HandleFunc("POST /notes/refine/import", s.writePOSTUpload(s.noteRefineImport))
	mux.HandleFunc("GET /maintain/confirm", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, "confirm", "立即维护", s.maintainConfirmVM())
	})
	mux.HandleFunc("POST /maintain", s.writePOST(s.runMaintain))

	// 「读全文」：事件正文超长被外置到 event_blobs，这里给出原文
	// （与 `mnemo blob --event` 同一份 eventFullText，不重写取数逻辑）。
	mux.HandleFunc("GET /sessions/{id}/events/{eid}", s.eventFull)

	// /api/*：与上面的页面**同一份 view-model**，只是不渲染模板。
	// 这条是"界面一套/脚本一套"的唯一防线（见 ui_view.go 顶部注释）。
	mux.HandleFunc("GET /api/overview", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.overviewVM()
		writeJSON(w, vm, err)
	})
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.sessionsVM(uiInt(r, "page", 1), r.URL.Query().Get("q"), r.URL.Query().Get("project"))
		writeJSON(w, vm, err)
	})
	mux.HandleFunc("GET /api/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.sessionVM(r.PathValue("id"), uiInt(r, "page", 1))
		if errors.Is(err, errUINotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, vm, err)
	})
	mux.HandleFunc("GET /api/notes", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		vm, err := s.notesVM(q.Get("kind"), q.Get("state"), q.Get("project"))
		writeJSON(w, vm, err)
	})
	mux.HandleFunc("GET /api/pages", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.pagesVM(r.URL.Query().Get("project"))
		writeJSON(w, vm, err)
	})
	mux.HandleFunc("GET /api/cards", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.cardsVM(r.URL.Query().Get("project"))
		writeJSON(w, vm, err)
	})
	mux.HandleFunc("GET /api/timeline", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		per, _ := strconv.Atoi(q.Get("per"))
		vm, err := s.timelineVM(q.Get("since"), q.Get("until"), q.Get("project"), per)
		writeJSON(w, vm, err)
	})
	mux.HandleFunc("GET /api/docs", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.docsVM(r.URL.Query().Get("root"))
		writeJSON(w, vm, err)
	})
	// api/recall 与页面吃同一个 recallVM：JSON 里的 query/hits/stats
	// 就是 `mnemo recall --json` 那三个键，脚本和界面看到的是同一份数字。
	mux.HandleFunc("GET /api/recall", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.recallVM(r)
		writeJSON(w, vm, err)
	})
	mux.HandleFunc("GET /api/trend", func(w http.ResponseWriter, r *http.Request) {
		vm, err := s.trendVM()
		writeJSON(w, vm, err)
	})
	return s.guard(mux)
}

// eventFull 输出一条事件的完整原文（纯文本）。
//
// 先核对事件确实属于这个会话：事件 id 是全局序号，直接读等于给了一个
// "猜 id 看别人会话"的口子（同一台机器上虽然只有自己，但没有理由留）。
func (s *uiServer) eventFull(w http.ResponseWriter, r *http.Request) {
	sid, err := resolveSession(s.db, r.PathValue("id"))
	if err != nil {
		http.Error(w, "找不到这个会话", http.StatusNotFound)
		return
	}
	eid, err := strconv.ParseInt(r.PathValue("eid"), 10, 64)
	if err != nil || eid <= 0 {
		http.Error(w, "事件 id 不是数字", http.StatusNotFound)
		return
	}
	var owner string
	if err := s.db.R().QueryRow(`SELECT session_id FROM events WHERE id = ?`, eid).Scan(&owner); err != nil || owner != sid {
		http.Error(w, "找不到这条事件", http.StatusNotFound)
		return
	}
	text, _, err := eventFullText(s.db, eid)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, text)
}

// sessionDetail 会话详情：id 不在库里就 404（别渲染一个空页，那看着像"这个会话没内容"）。
//
// 事件流与「读全文」链接都在 ui_view.go 的 sessionVM 里，这里只管路由与错误码。
func (s *uiServer) sessionDetail(w http.ResponseWriter, r *http.Request) {
	vm, err := s.sessionVM(r.PathValue("id"), uiInt(r, "page", 1))
	switch {
	case errors.Is(err, errUINotFound):
		http.Error(w, "找不到这个会话（mnemo sessions ls 看可用列表）", http.StatusNotFound)
	case err != nil:
		http.Error(w, "读会话失败: "+err.Error(), http.StatusInternalServerError)
	default:
		s.render(w, r, "session", "会话 "+vm.Meta.Short, vm)
	}
}

// guard Host 校验 + 安全头。middleware 而不是每页各写一遍：
// 漏一页就等于漏一个入口。
func (s *uiServer) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			http.Error(w, "只接受本机回环地址访问（Host 头不被接受）", http.StatusMisdirectedRequest)
			return
		}
		w.Header().Set("Content-Security-Policy", uiCSP)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// render 先渲染到内存再写回：模板报错时能干净地回 500，
// 而不是把半个页面 + 200 甩给浏览器。
func (s *uiServer) render(w http.ResponseWriter, r *http.Request, page, title string, data any) {
	s.renderAuto(w, r, page, title, data, 0)
}

// renderAuto 同 render，但允许"过 N 秒自动刷新"（长任务进行中的页面用）。
func (s *uiServer) renderAuto(w http.ResponseWriter, r *http.Request, page, title string, data any, refresh int) {
	t, ok := s.tmpl[page]
	if !ok {
		http.Error(w, "页面不存在", http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	pg := uiPage{Title: title, Nav: page, Data: data, Flash: uiFlash(q.Get("ok"), q.Get("n")),
		AutoRefresh: refresh}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", pg); err != nil {
		fmt.Fprintf(os.Stderr, "mnemo ui: 渲染 %s 失败: %v\n", page, err)
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

// ---------- M2 写操作的地基 ----------

// newUIToken 生成 CSRF token（128 bit，够长就行）。
func newUIToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成 CSRF token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// writePOST 写路由的统一入口：只在 POST 上、只收小表单、必须带 CSRF token。
//
// 三道闸各自挡一类东西：
//  1. Sec-Fetch-Site —— 别的网站在浏览器里 POST 到 127.0.0.1（csrf 的第一道，现代浏览器都有）；
//  2. Origin —— 老的/不带 Sec-Fetch-Site 的浏览器，退一步比对 Origin 与自己的 Host；
//  3. token —— 前两道都能缺（用户关了头、或非浏览器客户端），token 才是硬的那一道：
//     它的值只出现在我们自己渲染的 HTML 里，跨源页面读不到（同源策略）。
//
// 注意：这一层**不做业务判断**，只判"这个请求有没有资格执行写操作"。
func (s *uiServer) writePOST(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 表单很小，给个上限：写接口不该被用来灌库
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := s.checkUIPost(r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if err := fn(w, r); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	}
}

func (s *uiServer) checkUIPost(r *http.Request) error {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
		return fmt.Errorf("写请求必须是表单提交（Content-Type: application/x-www-form-urlencoded），收到 %q", ct)
	}
	if err := s.checkSameOrigin(r); err != nil {
		return err
	}
	if err := r.ParseForm(); err != nil {
		return fmt.Errorf("解析表单: %w", err)
	}
	return s.checkCSRF(r)
}

// writePOSTUpload 同上，但允许 multipart（笔记改写结果是一份 .jsonl 文件）。
//
// 上限 8 MB：50 条改写结果的 JSONL 只有几十 KB，8 MB 纯属“别拿它灌库”。
func (s *uiServer) writePOSTUpload(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "multipart/form-data") {
			http.Error(w, fmt.Sprintf("这个接口只收 multipart 上传（Content-Type: multipart/form-data），收到 %q", ct), http.StatusForbidden)
			return
		}
		if err := s.checkSameOrigin(r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			http.Error(w, "解析上传失败: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.checkCSRF(r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if err := fn(w, r); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	}
}

// checkSameOrigin 两道浏览器侧门闸（跨站/跨源），与 token 互补。
func (s *uiServer) checkSameOrigin(r *http.Request) error {
	if v := r.Header.Get("Sec-Fetch-Site"); v != "" && v != "same-origin" && v != "none" {
		return fmt.Errorf("拒绝跨站请求（Sec-Fetch-Site: %s）", v)
	}
	if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
		return fmt.Errorf("拒绝跨源请求（Origin: %s，本站是 http://%s）", o, r.Host)
	}
	return nil
}

func (s *uiServer) checkCSRF(r *http.Request) error {
	got := r.PostFormValue("csrf")
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
		return errors.New("CSRF token 不对（页面开太久了？刷新一下再点）")
	}
	return nil
}

// withWriteDB 写请求专用的库连接：**只在写的时候开**，用完就关。
//
// 界面进程平时只有一条只读连接（store.OpenRead），写操作各开各的写连接，
// 与 CLI 完全同一条路径（同一个 store.Open + 同一批 store 方法）。
func (s *uiServer) withWriteDB(fn func(db *store.DB) error) error {
	db, err := store.Open(s.dbPath)
	if err != nil {
		return fmt.Errorf("打开写连接: %w", err)
	}
	defer db.Close()
	return fn(db)
}

// noteConfirm 笔记接受/拒绝的确认页（第一步：只显示，不写库）。
func (s *uiServer) noteConfirm(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "笔记 id 不是数字", http.StatusNotFound)
		return
	}
	vm, err := s.noteConfirmVM(id, r.URL.Query().Get("action"))
	switch {
	case errors.Is(err, errUINotFound):
		http.Error(w, "找不到这条笔记", http.StatusNotFound)
	case errors.Is(err, errUIBadRequest):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		http.Error(w, "读笔记失败: "+err.Error(), http.StatusInternalServerError)
	default:
		s.render(w, r, "confirm", vm.Heading, vm)
	}
}

// setNoteState 执行接受/拒绝：写连接只在这一次请求里开，方法复用 CLI 的
// acceptNotes / rejectNotes（口径只有一处）。
//
// 引文核验（v18）在界面这一侧**不给 --force**：界面是"顺手点一下"的地方，
// 让它一键接受未核验的结论，等于把这道闸关掉。核验不过时界面会把原因显示出来
// （去 CLI 加引文或显式 --force 是人的决定，不是点一下的决定）。
func (s *uiServer) setNoteState(w http.ResponseWriter, r *http.Request, action string) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return fmt.Errorf("%q 不是笔记 id", r.PathValue("id"))
	}
	var n int
	err = s.withWriteDB(func(db *store.DB) error {
		var e error
		if action == "accept" {
			// 注意别写 `r, e := …`：那会在 if 块里**新声明**一个 e，外层 e 永远是 nil ——
			// 界面于是把"引文核验没过"当成成功（staticcheck SA4006 抓出来的真 bug）。
			var r acceptResult
			r, e = acceptNotes(db, []int64{id}, false)
			n = r.Accepted
			if e == nil && len(r.Rejected) > 0 {
				e = fmt.Errorf("%s", r.Rejected[0])
			}
		} else {
			n, e = rejectNotes(db, []int64{id})
		}
		return e
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("笔记 #%d 不存在", id)
	}
	// 303：让浏览器把"刚才那个 POST"换成 GET，刷新不会重复提交
	s.invalidateHealth()
	http.Redirect(w, r, "/notes?ok="+action+"&n="+strconv.Itoa(n), http.StatusSeeOther)
	return nil
}

// notesBatchConfirm 批量接受/拒绝的第一步：只显示会动到哪几条。
func (s *uiServer) notesBatchConfirm(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ids := parseInt64s(q["ids"])
	vm, err := s.notesBatchConfirmVM(ids, q.Get("action"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.render(w, r, "confirm", "批量处理笔记", vm)
}

// setNotesStateBatch 批量接受/拒绝的第二步：校验 CSRF + 逐条改状态。
//
// 与单条共用 acceptNotes/rejectNotes（口径只写一处），但 id 从表单来，
// 所以要么全在库里、要么一起报错 —— 只跳过不存在的，不静默成功。
func (s *uiServer) setNotesStateBatch(w http.ResponseWriter, r *http.Request, action string) error {
	if err := r.ParseForm(); err != nil {
		return err
	}
	ids := parseInt64s(r.PostForm["ids"])
	if len(ids) == 0 {
		return fmt.Errorf("没有选中任何笔记")
	}
	if len(ids) > uiNotesBatchMax {
		return fmt.Errorf("一次最多 %d 条", uiNotesBatchMax)
	}
	var n int
	if err := s.withWriteDB(func(db *store.DB) error {
		var e error
		if action == "accept" {
			var r acceptResult
			r, e = acceptNotes(db, ids, false)
			n = r.Accepted
			if e == nil && len(r.Rejected) > 0 {
				e = fmt.Errorf("%d 条没通过引文核验（第一条：%s）", len(r.Rejected), r.Rejected[0])
			}
		} else {
			n, e = rejectNotes(db, ids)
		}
		return e
	}); err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("选中的笔记都不存在")
	}
	s.invalidateHealth()
	http.Redirect(w, r, "/notes?ok=batch-"+action+"&n="+strconv.Itoa(n), http.StatusSeeOther)
	return nil
}

// noteRefineExport 导出待改写笔记（GET，只读、不落盘：直接下载）。
//
// 为什么是下载而不是往磁盘写文件：GUI 在本机跑，写文件要选目录、还得清理；
// 浏览器下载就是“把这份 JSONL 拿去跑你自己的批处理”，一步到位。
// 默认导出 provisional 而不是 pending —— 真正积压的是前者（抽取出来的候选）。
func (s *uiServer) noteRefineExport(w http.ResponseWriter, r *http.Request) {
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if state == "" {
		state = "provisional"
	}
	if state != "provisional" && state != "pending" {
		http.Error(w, "state 只能是 provisional 或 pending", http.StatusBadRequest)
		return
	}
	limit := 50
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v <= 500 {
		limit = v
	}
	if err := requireTierFor(s.db, "note-refine"); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !modelcfg.Enabled(s.db, "note-refine") {
		http.Error(w, "note-refine 开关没开（mnemo model on note-refine）", http.StatusBadRequest)
		return
	}
	notes, err := s.db.ListNotes("", "", state, limit)
	if err != nil {
		http.Error(w, "读笔记失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, n := range notes {
		if err := enc.Encode(map[string]any{"id": n.ID, "payload": fmt.Sprintf(refinePrompt, n.Text)}); err != nil {
			http.Error(w, "生成 JSONL 失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/jsonl; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="mnemo-notes-%s-%s.jsonl"`,
		state, time.Now().Format("20060102-1504")))
	w.Header().Set("X-Mnemo-Notes", strconv.Itoa(len(notes)))
	_, _ = w.Write(buf.Bytes())
}

// noteRefineImport 上传批处理结果并回写（multipart 表单，字段 file；accept=1 时转 accepted）。
//
// 回写走 importRefinedFrom：与 CLI 的 `note refine --import` 同一个函数，
// 于是“哪些行会被跳（id=0 / 空正文 / 超 200 rune）”只有一处口径。
func (s *uiServer) noteRefineImport(w http.ResponseWriter, r *http.Request) error {
	if err := requireTierFor(s.db, "note-refine"); err != nil {
		return err
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		return errors.New("要上传改写结果文件（表单字段名 file）")
	}
	defer f.Close()
	accept := r.PostFormValue("accept") == "1"
	var n int
	if err := s.withWriteDB(func(db *store.DB) error {
		var e error
		n, e = importRefinedFrom(db, f, accept)
		return e
	}); err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("文件 %s 里没有可回写的行（每行需要 {\"id\":数字,\"out\":\"改写后的句子\"}）", hdr.Filename)
	}
	s.invalidateHealth()
	http.Redirect(w, r, "/notes?ok=refine-import&n="+strconv.Itoa(n), http.StatusSeeOther)
	return nil
}

// parseInt64s 把表单/查询里的字符串 id 列表转成 int64（跳过非法值，不报错）。
func parseInt64s(vals []string) []int64 {
	out := make([]int64, 0, len(vals))
	for _, v := range vals {
		if id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// runMaintain 用户点「立即维护」：后台拉起一次维护，立刻返回。
//
// 复用 spawnMaintain（inject/mcp 用的同一个函数）：它自己抢文件锁、Setsid 脱离、
// 父进程退出不带走子进程。界面这边**不拿写连接、不等结果**——维护跑完的状态
// 由总览页的保鲜那一块显示（maint.Status(db)）。
func (s *uiServer) runMaintain(w http.ResponseWriter, r *http.Request) error {
	// 库比二进制新时绝不动它（2026-11-26 事故的闸），与 maybeSpawnMaintain 同一判据
	if v := dbSchemaVersion(s.db); v > store.SchemaVersion {
		http.Redirect(w, r, "/?ok=maint-stale", http.StatusSeeOther)
		return nil
	}
	s.invalidateHealth()
	if !spawnMaintFn(s.dbPath) {
		http.Redirect(w, r, "/?ok=maint-busy", http.StatusSeeOther)
		return nil
	}
	http.Redirect(w, r, "/?ok=maint", http.StatusSeeOther)
	return nil
}

// pageDetail 页详情（正文 + 成员会话 + 历史版本）。id 不在库里 = 404。
func (s *uiServer) pageDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "页 id 不是数字", http.StatusNotFound)
		return
	}
	vm, err := s.pageDetailVM(id)
	switch {
	case errors.Is(err, errUINotFound):
		http.Error(w, "没有这一页（mnemo page ls 看可用列表）", http.StatusNotFound)
	case err != nil:
		http.Error(w, "读页失败: "+err.Error(), http.StatusInternalServerError)
	default:
		s.render(w, r, "page", vm.Page.Question, vm)
	}
}

// pageEditForm 编辑表单（GET，只显示不写）。
func (s *uiServer) pageEditForm(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "页 id 不是数字", http.StatusNotFound)
		return
	}
	vm, err := s.pageEditVM(id)
	switch {
	case errors.Is(err, errUINotFound):
		http.Error(w, "没有这一页（mnemo page ls 看可用列表）", http.StatusNotFound)
	case err != nil:
		http.Error(w, "读页失败: "+err.Error(), http.StatusInternalServerError)
	default:
		s.render(w, r, "pageedit", "编辑页 #"+r.PathValue("id"), vm)
	}
}

// pageSave 保存页（表单本身就是二次确认：打开 → 改 → 提交）。
//
// 校验放在这里而不是模板：空问题/空正文/超上限都要给一句人话，
// 而且**不能静默不改**（store 的 patch 语义是"空串 = 不改"，那会让人以为存上了）。
func (s *uiServer) pageSave(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return fmt.Errorf("%q 不是页 id", r.PathValue("id"))
	}
	question := strings.TrimSpace(r.PostFormValue("question"))
	content := r.PostFormValue("content")
	keywords := strings.TrimSpace(r.PostFormValue("keywords"))
	if question == "" {
		return errors.New("标题不能空：它是这一页的身份（要删整页用 mnemo page rm）")
	}
	if strings.TrimSpace(content) == "" {
		return errors.New("正文不能空（要删整页用 mnemo page rm）")
	}
	if len(content) > store.PageMaxBytes {
		return fmt.Errorf("正文 %d 字节，超过上限 %d", len(content), store.PageMaxBytes)
	}
	// 乐观并发：表单带打开时的 rev。对不上就**不写**，渲染冲突页（带差异），让用户自己决定怎么合。
	// 不比对的话，两个标签页同时改，后保存的会静默覆盖前一个 —— 而页正文是长期资产，丢了你不会发现。
	baseRev, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("rev")))
	if err != nil || baseRev < 0 {
		return errors.New("表单缺少版本号（rev）：刷新页面重新打开这一页再改")
	}
	// 成员会话：表单总会带这个字段，所以**留空 = 清空成员**（会话本身不动，只是不再属于这一页）。
	// 这一条与 CLI 的 `--sessions ""` 同一个语义（不传 = 不改）。
	mem := splitCSV(r.PostFormValue("sessions"))
	if mem == nil {
		mem = []string{}
	}
	var ok, conflict bool
	var cur *store.Page
	if err := s.withWriteDB(func(db *store.DB) error {
		p, err := db.PageByID(id)
		if err != nil {
			return err
		}
		if p == nil {
			return nil // ok=false → 下面回 400
		}
		if p.Revision != baseRev {
			cur, conflict = p, true
			return nil // 不写
		}
		ok, err = db.UpdatePage(id, store.PagePatch{
			Question: question, ContentMD: content, Keywords: keywords, Sessions: mem,
		})
		return err
	}); err != nil {
		return err
	}
	if conflict && cur != nil {
		d := lineDiff(cur.ContentMD, content)
		add, del := diffStat(d)
		s.render(w, r, "pageconflict", "这一页刚被改过：没保存", uiPageConflict{
			Heading: "这一页刚被改过：没有保存",
			Detail: fmt.Sprintf("你打开的基线是 rev %d，现在是 rev %d。为了不覆盖别人的改动，这次提交没有写库。"+
				"下面是「现在的正文」与「你这次提交的正文」的差异 —— 需要的话先复制走，再基于当前版重新编辑。",
				baseRev, cur.Revision),
			Diff: d, Add: add, Del: del,
			EditHref: fmt.Sprintf("/pages/%d/edit", id),
			ViewHref: fmt.Sprintf("/pages/%d", id),
			Back:     "/pages",
		})
		return nil
	}
	if !ok {
		return fmt.Errorf("没有 #%d 这一页", id)
	}
	http.Redirect(w, r, "/pages/"+strconv.FormatInt(id, 10)+"?ok=page-save", http.StatusSeeOther)
	return nil
}

// pageDeleteConfirm 删页的确认页（GET，只显示）。
func (s *uiServer) pageDeleteConfirm(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "页 id 不是数字", http.StatusNotFound)
		return
	}
	vm, err := s.pageDeleteVM(id)
	switch {
	case errors.Is(err, errUINotFound):
		http.Error(w, "没有这一页（mnemo page ls 看可用列表）", http.StatusNotFound)
	case err != nil:
		http.Error(w, "读页失败: "+err.Error(), http.StatusInternalServerError)
	default:
		s.render(w, r, "confirm", vm.Heading, vm)
	}
}

// pageDelete 真删：走 store.DeletePage（连带成员关系与 page_revisions），然后回列表。
func (s *uiServer) pageDelete(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return fmt.Errorf("%q 不是页 id", r.PathValue("id"))
	}
	var ok bool
	if err := s.withWriteDB(func(db *store.DB) error {
		var e error
		ok, e = db.DeletePage(id)
		return e
	}); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("没有 #%d 这一页", id)
	}
	http.Redirect(w, r, "/pages?ok=page-rm", http.StatusSeeOther)
	return nil
}

// pagePin 锁定/解锁一页（pinned 的页不会被模型重建覆盖）。
//
// 单次 POST 就够（不是破坏性操作），但会 +1 版本：pin 也是"这一页变了"，
// 放进 page_revisions 比悄悄改一个布尔更符合"页是谁什么时候动过的"。
func (s *uiServer) pagePin(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return fmt.Errorf("%q 不是页 id", r.PathValue("id"))
	}
	on := r.PostFormValue("state") == "on"
	var ok bool
	if err := s.withWriteDB(func(db *store.DB) error {
		var e error
		ok, e = db.UpdatePage(id, store.PagePatch{Pinned: &on})
		return e
	}); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("没有 #%d 这一页", id)
	}
	code := "page-unpin"
	if on {
		code = "page-pin"
	}
	http.Redirect(w, r, fmt.Sprintf("/pages/%d?ok=%s", id, code), http.StatusSeeOther)
	return nil
}

// pageRevs 一页的历史版本列表。
func (s *uiServer) pageRevs(w http.ResponseWriter, r *http.Request) {
	id, ok := uiIDParam(r.PathValue("id"))
	if !ok {
		http.Error(w, "页 id 不是数字", http.StatusNotFound)
		return
	}
	vm, err := s.pageRevsVM(id)
	switch {
	case errors.Is(err, errUINotFound):
		http.Error(w, "没有这一页（mnemo page ls 看可用列表）", http.StatusNotFound)
	case err != nil:
		http.Error(w, "读历史版本失败: "+err.Error(), http.StatusInternalServerError)
	default:
		s.render(w, r, "pagerevs", "历史版本 · #"+r.PathValue("id"), vm)
	}
}

// pageRev 某一版正文 + 与当前版的 diff。
func (s *uiServer) pageRev(w http.ResponseWriter, r *http.Request) {
	id, ok := uiIDParam(r.PathValue("id"))
	if !ok {
		http.Error(w, "页 id 不是数字", http.StatusNotFound)
		return
	}
	rev, ok := uiIDParam(r.PathValue("rev"))
	if !ok {
		http.Error(w, "版本号不是数字", http.StatusNotFound)
		return
	}
	vm, err := s.pageRevVM(id, int(rev))
	switch {
	case errors.Is(err, errUINotFound):
		http.Error(w, "没有这一版（可能已被删页带走）", http.StatusNotFound)
	case err != nil:
		http.Error(w, "读历史版本失败: "+err.Error(), http.StatusInternalServerError)
	default:
		s.render(w, r, "pagerev", fmt.Sprintf("rev %d · #%d", rev, id), vm)
	}
}

// noteEditForm 笔记编辑表单（GET，只显示不写）。
func (s *uiServer) noteEditForm(w http.ResponseWriter, r *http.Request) {
	id, ok := uiIDParam(r.PathValue("id"))
	if !ok {
		http.Error(w, "笔记 id 不是数字", http.StatusNotFound)
		return
	}
	vm, err := s.noteEditVM(id)
	switch {
	case errors.Is(err, errUINotFound):
		http.Error(w, "找不到这条笔记（mnemo note ls 看列表）", http.StatusNotFound)
	case err != nil:
		http.Error(w, "读笔记失败: "+err.Error(), http.StatusInternalServerError)
	default:
		s.render(w, r, "noteedit", "编辑笔记 #"+r.PathValue("id"), vm)
	}
}

// noteSave 保存笔记（正文/kind/state/project）。
//
// 乐观并发：表单带打开时的 updated_at（毫秒），保存时比对；对不上就渲染冲突提示、**不写库**。
// 笔记没有 revision 列（一句话的东西不值得留整段历史），updated_at 足够当"这一版"的指纹。
func (s *uiServer) noteSave(w http.ResponseWriter, r *http.Request) error {
	id, ok := uiIDParam(r.PathValue("id"))
	if !ok {
		return fmt.Errorf("%q 不是笔记 id", r.PathValue("id"))
	}
	text := strings.TrimSpace(r.PostFormValue("text"))
	when, err := strconv.ParseInt(strings.TrimSpace(r.PostFormValue("at")), 10, 64)
	if err != nil {
		return errors.New("表单缺少版本号（at）：刷新页面重新打开这条笔记再改")
	}
	if text == "" {
		return errors.New("正文不能空（要删这条用拒绝 / mnemo note rm）")
	}
	if len(text) > store.NoteMaxBytes {
		return fmt.Errorf("正文 %d 字节，超过上限 %d", len(text), store.NoteMaxBytes)
	}
	patch := store.NotePatch{
		Text:    text,
		Kind:    r.PostFormValue("kind"),
		State:   r.PostFormValue("state"),
		Project: strings.TrimSpace(r.PostFormValue("project")),
	}
	var conflict bool
	var cur store.Note
	if err := s.withWriteDB(func(db *store.DB) error {
		notes, err := db.NotesByIDs([]int64{id})
		if err != nil {
			return err
		}
		n, found := notes[id]
		if !found {
			return fmt.Errorf("笔记 #%d 不存在", id)
		}
		cur = n
		if n.UpdatedAt != when {
			conflict = true
			return nil // 不写：交给下面渲染冲突页
		}
		_, err = db.UpdateNote(id, patch)
		return err
	}); err != nil {
		return err
	}
	if conflict {
		// 冲突用页面说，而不是 400 纯文本：用户需要看到"现在是什么"再决定怎么合
		vm := uiNoteEdit{Note: cur, When: agoText(cur.UpdatedAt), PostTo: fmt.Sprintf("/notes/%d/edit", id),
			Back: "/notes", CSRF: s.token, Kinds: store.NoteKinds, States: store.NoteStates,
			MaxBytes: store.NoteMaxBytes,
			Conflict: true}
		if strings.TrimSpace(cur.PrevText) != "" {
			vm.DiffBefore, vm.DiffAfter = diffText(cur.PrevText, cur.Text)
		}
		s.render(w, r, "noteedit", "这条笔记刚被改过", vm)
		return nil
	}
	http.Redirect(w, r, "/notes?ok=note-save", http.StatusSeeOther)
	return nil
}

// uiIDParam 解析路径里的正整数 id（坏值一律当"没有这个东西"）。
func uiIDParam(sv string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(sv), 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// healthVM 体检摘要（带 10 s 缓存）。
//
// 为什么不缓存整个 overviewVM：config dump 那部分很便宜（几条 COUNT），
// 真正贵的是 doctorReport 的 41 项检查；分开缓存也避免了计数跟着一起变旧。
func (s *uiServer) healthVM() uiHealth {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if s.healthSet && time.Since(s.healthAt) < uiHealthTTL {
		return s.healthVal
	}
	col := &lineCollect{}
	problems := doctorReport(col, s.dbPath, s.db, 24, 168, 0.1)
	rows := col.Rows()
	h := uiHealth{Problems: problems, Checks: rows}
	for _, r := range rows {
		if r.Level == "ok" {
			h.OK++
		}
	}
	s.healthVal, s.healthAt, s.healthSet = h, time.Now(), true
	return h
}

// invalidateHealth 写操作后打掉健康缓存（"我刚点了维护，刷新就该看到新状态"）。
func (s *uiServer) invalidateHealth() {
	s.healthMu.Lock()
	s.healthSet = false
	s.healthMu.Unlock()
}
