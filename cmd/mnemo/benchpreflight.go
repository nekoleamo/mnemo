package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/retrieve"
)

// bench preflight：评测前置校验。
//
// 为什么要有它（2026-12-06）：评测的纪律一直只写在文档 §0 里（"跑快照、别在机器忙时跑、
// 重排要么确认开着要么确认关着"），靠人记。于是出现了两次真实事故：
//  1. 服务被前面的评测灌满 → paraphrase 从 23/25/27 掉到 20/24/27，看着像参数改坏了；
//  2. 重排的在/不在从来没记进成绩行 → 外部基准 LME −5 @1、LoCoMo +159 @1 只能靠猜。
//
// 这条命令把三条纪律变成代码：**不过线就 exit≠0**，并且每个判据都打印"为什么"。
// 周任务与所有 bench 入口先调它（`mnemo-weekly.sh`）。

// preflightItem 一条前置校验结果。
type preflightItem struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	Skip   bool   `json:"skip,omitempty"` // 不适用（比如没配重排）
}

func benchPreflightCmd() *cobra.Command {
	var dbPath string
	var allowLive, asJSON bool
	c := &cobra.Command{
		Use:   "preflight",
		Short: "评测前置校验：库是不是快照 · 机器忙不忙 · 重排真能用吗 · 有没有人在并发评测",
		Long: `跑评测前先过这几关（每条都打印"为什么"，不过线 exit≠0）：

  1. **库必须是快照**：活库上有后台维护在重建页/卡，当前会话还在涨 —— 同一套集过一周就不再是同一批数。
  2. **机器不能忙**：load/核数 > 阈值时，重排会整批超时降级（实测 paraphrase 23→20、p95 649ms）。
  3. **重排要么确认开着、要么确认关着**：非本机地址必须显式 MNEMO_RERANK_REMOTE=1，否则一个包都不发、
     静默放行原顺序；配了地址但探活失败同样拦。
  4. **同一个库不许并发评测**：两份评测抢同一份 sqlite + 同一个重排服务，两份数字都不可信。

前三条就是 docs/实测与基线.md §0 的三条纪律，现在由代码守。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			items, unlocked := runPreflight(dbPath, allowLive)
			if unlocked != nil {
				defer unlocked()
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(items); err != nil {
					return err
				}
			} else {
				fmt.Fprintln(out, "评测前置校验（三条纪律 + 并发锁）：")
				for _, it := range items {
					mark := "✓"
					switch {
					case it.Skip:
						mark = "·"
					case !it.OK:
						mark = "⚠"
					}
					fmt.Fprintf(out, "  %s %-16s %s\n", mark, it.Name, it.Detail)
				}
				fmt.Fprintln(out, "\n纪律（docs/实测与基线.md §0，现在由这条命令守）：")
				fmt.Fprintln(out, "  ① 只在快照上量（`mnemo db backup --out <快照>`），活库上的数不进趋势、不进文档")
				fmt.Fprintln(out, "  ② 同一套集换档位能差 0.04 —— 记数必须同时记档位与版本（bench_results v20 四列）")
				fmt.Fprintln(out, "  ③ 重排的在/不在要写进口径：它是纯重排器，只动 @1 不动 @8")
			}
			var failed []string
			for _, it := range items {
				if !it.OK && !it.Skip {
					failed = append(failed, it.Name)
				}
			}
			if len(failed) > 0 {
				return fmt.Errorf("前置校验没过：%s（修法见上面每条的说明）", strings.Join(failed, " · "))
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "要评测的库（默认库；活库会被拦）")
	c.Flags().BoolVar(&allowLive, "allow-live", false, "明知是活库也放行（只降级成提示，仍会写进报告）")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出（周任务/脚本用）")
	return c
}

// runPreflight 跑全部校验；第二个返回值非空时是"释放并发锁"的函数。
func runPreflight(dbPath string, allowLive bool) ([]preflightItem, func()) {
	var items []preflightItem
	if ok, detail := snapshotVerdictIn(dbPath, os.TempDir()); ok || allowLive {
		if !ok {
			detail = "（--allow-live 放行，但这批数只作参考）" + detail
		}
		items = append(items, preflightItem{Name: "库是快照", OK: true, Detail: detail})
	} else {
		items = append(items, preflightItem{Name: "库是快照", Detail: detail})
	}
	items = append(items, loadVerdict(preflightMaxLoad()))
	if ok, detail := rerankVerdict(); ok {
		items = append(items, preflightItem{Name: "重排通道", OK: true, Detail: detail, Skip: strings.HasPrefix(detail, "未启用")})
	} else {
		items = append(items, preflightItem{Name: "重排通道", Detail: detail})
	}
	lock, release := acquireBenchLock(dbPath)
	items = append(items, lock)
	return items, release
}

// snapshotVerdictIn "这个库是不是冻结快照"（tempRoot 可注入，测试用）。
//
// 三条判据按可信度排：有名片（`.snapshot`）> 在临时目录里 > 走到活库证据。
func snapshotVerdictIn(dbPath, tempRoot string) (bool, string) {
	if m, ok := readSnapshotMarker(dbPath); ok {
		return true, fmt.Sprintf("%s（%s 冻结）", filepath.Base(dbPath), time.UnixMilli(m.At).Format("01-02 15:04"))
	}
	if underTempRootIn(dbPath, tempRoot) {
		return true, fmt.Sprintf("%s（临时目录，按快照对待）", filepath.Base(dbPath))
	}
	if ev := liveDBEvidence(dbPath); len(ev) > 0 {
		return false, fmt.Sprintf("这是活库（%s）→ 先 mnemo db backup --db %s --out /tmp/snap.db，再 --db /tmp/snap.db",
			strings.Join(ev, "；"), dbPath)
	}
	return true, fmt.Sprintf("%s（没有活库迹象）", filepath.Base(dbPath))
}

// underTempRootIn 路径是否在指定目录下（livedb.go 的 underTempRoot 只认 os.TempDir()，
// 测试要能改这个根，所以这里抽出可注入版本）。
func underTempRootIn(dbPath, tempRoot string) bool {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return false
	}
	root, err := filepath.Abs(tempRoot)
	if err != nil {
		return false
	}
	return strings.HasPrefix(abs, root+string(filepath.Separator))
}

// preflightMaxLoad 每个核允许的 1 分钟负载（默认 1.0；MNEMO_PREFLIGHT_MAX_LOAD 可调）。
func preflightMaxLoad() float64 {
	if v := strings.TrimSpace(os.Getenv("MNEMO_PREFLIGHT_MAX_LOAD")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			return f
		}
	}
	return 1.0
}

// loadVerdict 机器忙不忙：1 分钟负载 / 核数 超过阈值就拦。
//
// 为什么这条排在"重排探活"前面：重排是失败放行的，机器忙时它整批超时降级，
// 而评测只会看到"分数掉了"（实测 paraphrase 23/25/27 → 20/24/27、p95 649ms）。
func loadVerdict(maxPerCore float64) preflightItem {
	load, err := loadAvg1()
	if err != nil {
		// 读不到负载不能算"通过"：那等于把“机器忙不忙”这条纪律静默关掉。
		// 走非 OK（preflightGate 把它当软项只警告，不让周任务整条挂掉）。
		return preflightItem{Name: "机器负载", Detail: fmt.Sprintf("读不到负载（%v）：没法判定机器闲不闲（这条不算通过）", err)}
	}
	cores := runtime.NumCPU()
	per := load / float64(cores)
	detail := fmt.Sprintf("1 分钟负载 %.2f / %d 核 = %.2f（阈值 %.2f）", load, cores, per, maxPerCore)
	if per > maxPerCore {
		detail += " → 机器在忙：重排会整批超时降级，等它闲下来再跑（或临时调 MNEMO_PREFLIGHT_MAX_LOAD）"
		return preflightItem{Name: "机器负载", Detail: detail}
	}
	return preflightItem{Name: "机器负载", OK: true, Detail: detail}
}

// loadAvg1 1 分钟负载（darwin: sysctl，linux: /proc/loadavg）。
func loadAvg1() (float64, error) {
	switch runtime.GOOS {
	case "linux":
		b, err := os.ReadFile("/proc/loadavg")
		if err != nil {
			return 0, err
		}
		f := strings.Fields(string(b))
		if len(f) == 0 {
			return 0, fmt.Errorf("/proc/loadavg 格式不对")
		}
		return strconv.ParseFloat(f[0], 64)
	case "darwin":
		// sysctl 在 /usr/sbin，而 cron/launchd/最小 shell 的 PATH 里常常没有它 ——
		// 用裸名会让 loadVerdict 永远读不到负载（闸门静默失效）。
		sysctl := "/usr/sbin/sysctl"
		if _, err := os.Stat(sysctl); err != nil {
			sysctl = "sysctl"
		}
		out, err := exec.Command(sysctl, "-n", "vm.loadavg").Output()
		if err != nil {
			return 0, err
		}
		f := strings.Fields(strings.Trim(string(out), "{} \n"))
		if len(f) == 0 {
			return 0, fmt.Errorf("vm.loadavg 格式不对")
		}
		return strconv.ParseFloat(f[0], 64)
	default:
		return 0, fmt.Errorf("不支持的平台 %s", runtime.GOOS)
	}
}

// rerankVerdict 重排通道：没配就是"没启用"（跳过），配了就必须真能回 200，
// 并且"远端地址但没开外发"这种组合要单独拦（那等于一个包都不发）。
func rerankVerdict() (bool, string) {
	url := strings.TrimSpace(os.Getenv("MNEMO_RERANK_URL"))
	remoteOn := strings.TrimSpace(os.Getenv("MNEMO_RERANK_REMOTE")) == "1"
	if url == "" {
		if remoteOn {
			return false, "设了 MNEMO_RERANK_REMOTE=1 但 MNEMO_RERANK_URL 是空的：开关开着却没有地址，口径不清 → 要么补地址，要么把开关去掉"
		}
		return true, "未启用（MNEMO_RERANK_URL 为空）：base 档本来就零模型，这不算问题"
	}
	if !retrieve.RerankIsLocal(url) && !remoteOn {
		return false, fmt.Sprintf("地址是远端（%s）但没开 MNEMO_RERANK_REMOTE=1：一个包都不发、重排静默放行 → 要么设 =1，要么改成 127.0.0.1", url)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	health := strings.TrimSuffix(url, "/rerank") + "/health"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, health, nil)
	if err != nil {
		return false, fmt.Sprintf("地址解析失败（%s）：%v", url, err)
	}
	start := time.Now()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, fmt.Sprintf("探活失败（%s）：%v → 重排会静默放行原顺序，等于没开", health, err)
	}
	res.Body.Close()
	ms := time.Since(start).Milliseconds()
	if res.StatusCode != http.StatusOK {
		return false, fmt.Sprintf("探活返回 %d（%s）：服务在但不健康", res.StatusCode, health)
	}
	where := "本机"
	if !retrieve.RerankIsLocal(url) {
		where = "**往机器外发**（MNEMO_RERANK_REMOTE=1）"
	}
	return true, fmt.Sprintf("%s · %s · 探活 %d ms", url, where, ms)
}

// acquireBenchLock 同库并发评测的互斥锁（第二个评测直接拒）。
//
// 用 `<db>.bench.lock` 而不是数据库锁：评测是**只读**跑快照，锁 sqlite 挡不住并发；
// 而两个人同时打同一个重排服务，两份数字都不可信。锁文件里写 pid/时间，stale（>2h）自动接管。
func acquireBenchLock(dbPath string) (preflightItem, func()) {
	// 锁路径用绝对路径：`--db ./snap.db` 与 `--db /tmp/snap.db` 指向同一份文件，
	// 用 Clean 会得到两个不同的锁文件，互斥形同虚设。
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = filepath.Clean(dbPath)
	}
	path := abs + ".bench.lock"
	if b, err := os.ReadFile(path); err == nil {
		if ok, holder := lockIsLive(string(b), path); ok {
			return preflightItem{Name: "并发评测", Detail: fmt.Sprintf("已有评测在跑（%s）→ 等它结束；确认是残留就删 %s", holder, path)}, nil
		}
		// stale：残留锁，接管（评测被 Ctrl-C 打断是常态，不能让它永久堵住）
		_ = os.Remove(path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return preflightItem{Name: "并发评测", Detail: fmt.Sprintf("拿不到锁 %s：%v", path, err)}, nil
	}
	fmt.Fprintf(f, "pid=%d\nat=%d\n", os.Getpid(), time.Now().Unix())
	f.Close()
	return preflightItem{Name: "并发评测", OK: true, Detail: "拿到锁（" + filepath.Base(path) + "）"},
		func() { _ = os.Remove(path) }
}

// lockIsLive 锁里的持有者还活着吗（>2 小时一律按残留处理：评测跑不了这么久）。
func lockIsLive(body, path string) (bool, string) {
	var pid int
	var at int64
	for _, ln := range strings.Split(body, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(ln), "pid="); ok {
			pid, _ = strconv.Atoi(v)
		}
		if v, ok := strings.CutPrefix(strings.TrimSpace(ln), "at="); ok {
			at, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	if at > 0 && time.Since(time.Unix(at, 0)) > 2*time.Hour {
		return false, ""
	}
	if pid <= 0 {
		// 没有 pid 的锁（老版本/半截文件）：按 mtime 判
		if fi, err := os.Stat(path); err == nil && time.Since(fi.ModTime()) > 2*time.Hour {
			return false, ""
		}
		return true, fmt.Sprintf("pid 未知（%s）", filepath.Base(path))
	}
	// 进程还在吗：信号 0 只是探测，不改状态。
	// Windows 没有 kill -0 语义（Signal(nil) 返回 EWINDOWS），探测不到一律按“还活着”
	// 处理 —— 宁可让人去删残留锁，也不要两份评测同时跑。
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false, ""
	}
	defer proc.Release()
	if err := proc.Signal(sigZero()); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return false, ""
		}
		return true, fmt.Sprintf("pid %d（无法探活）", pid)
	}
	return true, fmt.Sprintf("pid %d", pid)
}

// preflightGate eval / sweep / inject 这些评测入口的前置裁定。
//
// 硬项（库是快照 / 重排通道 / 并发锁）不过 → 返回错误，命令不跑；
// 软项（机器负载）只打印一行警告并继续 —— 忙的时候跑出来的数"不该与空闲时的比"，
// 但让整个周任务因为它挂掉，只会训练人去加 MNEMO_PREFLIGHT=0。
// MNEMO_PREFLIGHT=0 可以整体关掉（逃生阀，写进文档）。
// quiet：机器负载这类软警告是否也要打印。`--json` 的输出必须能直接被 json.Unmarshal，
// 所以那种模式下只留硬项错误（软警告在 `mnemo bench preflight` 里随时能看）。
// 返回值 release 非空时**由调用方在整个评测期间持有**（defer release）：
// 只在闸门期间拿锁等于没锁 —— 第二个评测会等第一个刚过闸就挤进来。
func preflightGate(cmd *cobra.Command, dbPath string, allowLive, withLock, quiet bool) (func(), error) {
	if v := strings.TrimSpace(os.Getenv("MNEMO_PREFLIGHT")); v == "0" {
		return nil, nil
	}
	var items []preflightItem
	var release func()
	if withLock {
		items, release = runPreflight(dbPath, allowLive)
	} else {
		items, _ = runPreflightNoLock(dbPath, allowLive)
	}
	var hard []string
	for _, it := range items {
		if it.Skip || it.OK {
			continue
		}
		if it.Name == "机器负载" {
			if !quiet {
				fmt.Fprintf(cmd.ErrOrStderr(), "⚠ %s（这组数字请只与同样负载下跑的比）\n", it.Detail)
			}
			continue
		}
		hard = append(hard, it.Name+"："+it.Detail)
	}
	if len(hard) > 0 {
		if release != nil {
			release() // 没过线就别继续持有
		}
		return nil, fmt.Errorf("评测前置校验没过：\n  %s", strings.Join(hard, "\n  "))
	}
	return release, nil
}

// runPreflightNoLock 与 runPreflight 相同但不拿并发锁（sweep 自己会一串串跑子评测，
// 它若持有锁，每个子评测都会把自己锁在门外）。
func runPreflightNoLock(dbPath string, allowLive bool) ([]preflightItem, func()) {
	var items []preflightItem
	if ok, detail := snapshotVerdictIn(dbPath, os.TempDir()); ok || allowLive {
		items = append(items, preflightItem{Name: "库是快照", OK: true, Detail: detail})
	} else {
		items = append(items, preflightItem{Name: "库是快照", Detail: detail})
	}
	items = append(items, loadVerdict(preflightMaxLoad()))
	if ok, detail := rerankVerdict(); ok {
		items = append(items, preflightItem{Name: "重排通道", OK: true, Detail: detail, Skip: strings.HasPrefix(detail, "未启用")})
	} else {
		items = append(items, preflightItem{Name: "重排通道", Detail: detail})
	}
	return items, nil
}
