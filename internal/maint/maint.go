// Package maint "记忆保鲜"：判断该不该跑维护、串行化、以及维护要做什么的顺序。
//
// 为什么要有这个包（这是架构决定，不是工具函数集合）：
// 一个开源记忆系统如果让用户**自己写 cron / launchd / Task Scheduler** 才能保鲜，
// 那等于把最容易出错、最平台相关、最容易忘记的一件事外包给用户 —— 装完不配，两周后
// 数据就停在装的那天，用户得到结论是"这系统不好用"。所以保鲜必须是产品能力的一部分。
//
// 但也不能为此常驻一个守护进程：本项目的硬约束是**默认零常驻**（idle CPU 0%）。
// 解法是"顺带维护"（opportunistic maintenance）：
//
//	mnemo inject   每轮对话都会跑一次（300 ms 预算）→ 只做一次**极廉价的判断**，
//	               该跑就 spawn 一个游离子进程去跑，自己立刻返回。
//	mnemo mcp      常驻时同样在后台判断一次。
//
// 于是：用户在用 agent → 数据在变 → 维护自动跟上；用户没在用 → 没有新数据 → 不需要维护。
// 两条前提都不需要用户配置任何计划任务。
package maint

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nekoleamo/mnemo/internal/store"
)

// meta 键。
const (
	metaLastAt        = "maint_last_at"         // 上次维护完成时间（毫秒）
	metaLastNote      = "maint_last_result"     // 上次维护的一句话结果（给人看）
	metaInterval      = "maint_interval_ms"     // 间隔（毫秒），默认 30 分钟
	metaEnabled       = "maint_enabled"         // 1 = 允许自动保鲜（默认 1）
	metaCaptureLastAt = "capture_last_at"       // 上次仅采集完成时间（毫秒），独立于全量维护
	metaCaptureNote   = "capture_last_result"   // 上次仅采集的一句话结果
	metaCaptureLagMin = "maint_capture_lag_min" // 最近一次“采集滞后”分钟数（供 --dry 回显）
)

// DefaultInterval 默认维护间隔：30 分钟。
//
// 为什么不是更短：增量索引实测 1.1 s（含 3 个新会话），30 分钟内新会话通常个位数，
// 再短就是白花钱（每小时 120 次磁盘扫描）；为什么不更长：一次对话可能持续半小时，
// 更长会让"今天刚聊的事"在当轮就想不起来。
const DefaultInterval = 30 * time.Minute

// DefaultCaptureInterval 默认仅采集快道间隔（5 分钟）。
//
// 2026-12-17 的硬证据：未索引的根源是“会话结束后到下一次 maintain”的丢失窗口
// （wf 会话目录按轮清、pi  prune 按 90 天删）—— 只采集把它从 30 分钟缩到 5 分钟。
const DefaultCaptureInterval = 5 * time.Minute

// LockStale 已废弃：锁改成内核锁后，持有者进程死掉即自动释放，不需要超时抢占。
//
// 保留常量是为了兼容老的诊断输出与测试引用；新代码不要依赖它。
const LockStale = 10 * time.Minute

// Config 维护配置（meta 优先，环境变量可覆盖）。
type Config struct {
	Enabled         bool
	Interval        time.Duration
	CaptureInterval time.Duration
}

// LoadConfig 读 meta + 环境变量。
//
// 环境变量：`MNEMO_MAINT=0` 关掉（本机/CI 用），`MNEMO_MAINT_INTERVAL=10m` 改间隔，
// `MNEMO_CAPTURE_INTERVAL=5m` 改仅采集快道间隔。
func LoadConfig(db *store.DB) Config {
	c := Config{Enabled: true, Interval: DefaultInterval, CaptureInterval: DefaultCaptureInterval}
	if v, err := db.MetaGet(metaEnabled); err == nil && v != "" {
		c.Enabled = v != "0"
	}
	if v, err := db.MetaGet(metaInterval); err == nil && v != "" {
		if ms, err := strconv.ParseInt(v, 10, 64); err == nil && ms > 0 {
			c.Interval = time.Duration(ms) * time.Millisecond
		}
	}
	if v := strings.TrimSpace(os.Getenv("MNEMO_MAINT")); v != "" {
		c.Enabled = v != "0" && !strings.EqualFold(v, "off") && !strings.EqualFold(v, "false")
	}
	if v := strings.TrimSpace(os.Getenv("MNEMO_MAINT_INTERVAL")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			c.Interval = d
		}
	}
	if v := strings.TrimSpace(os.Getenv("MNEMO_CAPTURE_INTERVAL")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			c.CaptureInterval = d
		}
	}
	return c
}

// CaptureLastRun 上次仅采集完成的时间（0 = 从没跑过）。
func CaptureLastRun(db *store.DB) int64 {
	v, err := db.MetaGet(metaCaptureLastAt)
	if err != nil || v == "" {
		return 0
	}
	ms, _ := strconv.ParseInt(v, 10, 64)
	return ms
}

// CaptureDue 仅采集快道该不该跑：与全量维护独立计时，只受总闸 MNEMO_MAINT=0 控制。
func CaptureDue(db *store.DB, now time.Time) (bool, string) {
	cfg := LoadConfig(db)
	if !cfg.Enabled {
		return false, "自动保鲜已关闭（MNEMO_MAINT=0 或 meta.maint_enabled=0）"
	}
	var srcs int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sources WHERE enabled = 1`).Scan(&srcs); err != nil {
		return false, fmt.Sprintf("采集源查询失败：%v", err)
	}
	if srcs == 0 {
		return false, "库里还没有采集源"
	}
	last := CaptureLastRun(db)
	if last == 0 {
		return true, "从没仅采集过"
	}
	elapsed := now.Sub(time.UnixMilli(last))
	if elapsed < 0 {
		// 时钟回拨 / last 时间戳在未来：不能因为负时长永久停住仅采集快道。
		return true, fmt.Sprintf("上次仅采集时间在未来（%s，时钟回拨）→ 视为到期", elapsed.Round(time.Second))
	}
	if elapsed < cfg.CaptureInterval {
		return false, fmt.Sprintf("距上次仅采集 %s（间隔 %s）", elapsed.Round(time.Second), cfg.CaptureInterval)
	}
	return true, fmt.Sprintf("距上次仅采集 %s ≥ 间隔 %s", elapsed.Round(time.Second), cfg.CaptureInterval)
}

// MarkCaptureDone 记录仅采集完成（不碰全量维护的 maint_last_at，否则全量间隔永远被刷新）。
func MarkCaptureDone(db *store.DB, at time.Time, note string) error {
	if err := db.MetaSet(metaCaptureLastAt, strconv.FormatInt(at.UnixMilli(), 10)); err != nil {
		return err
	}
	return db.MetaSet(metaCaptureNote, note)
}

// CaptureLagMinutes 最近一次记录到的“采集滞后”分钟数（--dry 回显）。
func CaptureLagMinutes(db *store.DB) int {
	v, err := db.MetaGet(metaCaptureLagMin)
	if err != nil || v == "" {
		return 0
	}
	n, _ := strconv.Atoi(v)
	if n < 0 {
		return 0
	}
	return n
}

// RecordCaptureLag 写入本次采集滞后分钟数（>=0），供日志与 --dry 查看。
func RecordCaptureLag(db *store.DB, min int) error {
	if min < 0 {
		min = 0
	}
	return db.MetaSet(metaCaptureLagMin, strconv.Itoa(min))
}

// LastRun 上次维护完成的时间（0 = 从没跑过）。
func LastRun(db *store.DB) int64 {
	v, err := db.MetaGet(metaLastAt)
	if err != nil || v == "" {
		return 0
	}
	ms, _ := strconv.ParseInt(v, 10, 64)
	return ms
}

// Due 判断"现在该不该跑维护"，并给出一句人话原因（doctor/日志用）。
//
// 三条不跑的理由：关掉了 / 还没到间隔 / 库里根本没有会话（全新库跑索引没意义）。
func Due(db *store.DB, now time.Time) (bool, string) {
	cfg := LoadConfig(db)
	if !cfg.Enabled {
		return false, "自动保鲜已关闭（MNEMO_MAINT=0 或 meta.maint_enabled=0）"
	}
	var sessions int
	err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL`).Scan(&sessions)
	if err != nil {
		return false, fmt.Sprintf("会话计数查询失败：%v", err)
	}
	if sessions == 0 {
		// 没有会话分两种：
		//   - 一个源都没登记 → 真的没东西可索引，不跑（首次使用由 ensureDetectedSources 登记）；
		//   - 有源但 0 会话 → 首索引没跑过。这恰恰是"只配了 MCP"的用户，必须跑，
		//     否则他永远拿到空库（P0-2）。
		var srcs int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM sources WHERE enabled = 1`).Scan(&srcs); err != nil {
			return false, fmt.Sprintf("采集源查询失败：%v", err)
		}
		if srcs == 0 {
			return false, "库里还没有会话（先 mnemo init && mnemo index）"
		}
		return true, "有采集源但库里还没有会话（首次索引）"
	}
	last := LastRun(db)
	if last == 0 {
		return true, "从没维护过"
	}
	elapsed := now.Sub(time.UnixMilli(last))
	if elapsed < 0 {
		// 时钟回拨 / last 时间戳在未来：不能因为负时长永久停住全量维护。
		return true, fmt.Sprintf("上次维护时间在未来（%s，时钟回拨）→ 视为到期", elapsed.Round(time.Second))
	}
	if elapsed < cfg.Interval {
		return false, fmt.Sprintf("距上次维护 %s（间隔 %s）", elapsed.Round(time.Second), cfg.Interval)
	}
	return true, fmt.Sprintf("距上次维护 %s ≥ 间隔 %s", elapsed.Round(time.Second), cfg.Interval)
}

// Lock 拿维护锁（防并发跑）。
//
// 用文件锁而不是 DB 行：维护里包含"重建派生层"，多进程同时跑会互相踩数据，
// 而这类问题在 SQLite 里只会表现为"数据偶尔不对"，极难排查。
//
// 锁本身是**内核锁**（Unix flock / Windows LockFileEx），不是 O_EXCL 标记文件：
// 进程被杀 / 被超时杀掉时内核自动释放，不存在"锁僵十分钟"。
// 锁文件会留在盘上（便于 `ls` 与诊断），内容只是拿锁的 pid，不代表持锁。
func Lock(dbPath string) (release func(), ok bool, err error) {
	f, busy, err := lockFile(LockPath(dbPath))
	if err != nil || busy {
		return func() {}, false, err
	}
	// 写入 pid 只为诊断（持锁与否看内核锁，不看内容）
	_ = f.Truncate(0)
	fmt.Fprintf(f, "%d\n", os.Getpid())
	return func() { unlockFile(f) }, true, nil
}

// Result 一次维护的结果。
type Result struct {
	Ran       bool         `json:"ran"`
	Reason    string       `json:"reason"`
	ElapsedMS int64        `json:"elapsed_ms"`
	Sources   []SourceStat `json:"sources,omitempty"`
	Notes     []string     `json:"notes,omitempty"`
}

// SourceStat 一个采集源的增量结果。
type SourceStat struct {
	ID       string `json:"id"`
	Files    int    `json:"files"`
	Skipped  int    `json:"skipped"`
	Sessions int    `json:"sessions"`
	Events   int    `json:"events"`
}

// MarkDone 记录维护完成（时间 + 一句话结果）。
func MarkDone(db *store.DB, at time.Time, note string) error {
	if err := db.MetaSet(metaLastAt, strconv.FormatInt(at.UnixMilli(), 10)); err != nil {
		return err
	}
	return db.MetaSet(metaLastNote, note)
}

// LastNote 上次维护的一句话结果。
func LastNote(db *store.DB) string {
	v, _ := db.MetaGet(metaLastNote)
	return v
}

// LockPath 供测试/CLI 打印。
func LockPath(dbPath string) string { return filepath.Clean(dbPath + ".maint.lock") }

// CaptureNote 上次仅采集的一句话结果（Status/doctor/UI 展示用）。
func CaptureNote(db *store.DB) string {
	v, _ := db.MetaGet(metaCaptureNote)
	return v
}

// Status 一行状态（doctor / inject --verbose 用）。
func Status(db *store.DB, now time.Time) string {
	cfg := LoadConfig(db)
	last := LastRun(db)
	if !cfg.Enabled {
		return "自动保鲜：关（MNEMO_MAINT=0）"
	}
	var base string
	if last == 0 {
		base = fmt.Sprintf("自动保鲜：开（间隔 %s，从没跑过）", cfg.Interval)
	} else {
		age := now.Sub(time.UnixMilli(last)).Round(time.Second)
		due, _ := Due(db, now)
		state := "未到期"
		if due {
			state = "待运行（下次用 mnemo 时自动跑）"
		}
		base = fmt.Sprintf("自动保鲜：开（间隔 %s，上次 %s 前，%s）", cfg.Interval, age, state)
	}
	capLast := CaptureLastRun(db)
	if capLast == 0 {
		return base + fmt.Sprintf(" · 仅采集：从没跑过（间隔 %s）", cfg.CaptureInterval)
	}
	capAge := now.Sub(time.UnixMilli(capLast)).Round(time.Second)
	n := []rune(cleanStatusText(CaptureNote(db)))
	if len(n) > 80 {
		n = append(n[:80], '…')
	}
	if len(n) > 0 {
		return base + fmt.Sprintf(" · 仅采集：上次 %s 前（间隔 %s，结果 %s）", capAge, cfg.CaptureInterval, string(n))
	}
	return base + fmt.Sprintf(" · 仅采集：上次 %s 前（间隔 %s）", capAge, cfg.CaptureInterval)
}

// cleanStatusText 把 meta 里来的自由文本清成终端安全的一行：
// 控制字符（含 ANSI ESC）丢弃，换行/回退压成空格，避免日志/UI 被注控制字符。
func cleanStatusText(s string) string {
	var b strings.Builder
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == '\x1b' {
			// 剥掉常见终端转义序列，不留参数残片：
			// CSI：ESC [ ...终止字节 @~；OSC/DCS/SOS/PM/APC：ESC ]/P/X/^/_ 负载体至 BEL(\x07) 或 ST(ESC \\)；
			// 其余单字符 ESC 连同其后一字节一起丢弃。
			if i+1 >= len(runes) {
				continue
			}
			switch runes[i+1] {
			case '[':
				i += 2
				for i < len(runes) && !(runes[i] >= '@' && runes[i] <= '~') {
					i++
				}
				continue
			case ']', 'P', 'X', '^', '_':
				i += 2
				for i < len(runes) {
					if runes[i] == '\x07' {
						break
					}
					if runes[i] == '\x1b' && i+1 < len(runes) && runes[i+1] == '\\' {
						i++
						break
					}
					i++
				}
				continue
			default:
				i++
				continue
			}
		}
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteRune(' ')
		case unicode.IsControl(r):
			continue
		case unicode.Is(unicode.Cf, r) && r != '\u200d': // 保留 ZWJ（U+200D）不拆 emoji 组合字形
			continue
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if onlyInvisible(out) {
		return "" // 孤立的 ZWJ/变体选择符/修饰符不构成可见内容，不能让判空失效
	}
	return out
}

// onlyInvisible 是否只剩空白与不可见修饰字符（ZWJ/ZWNJ、Mn/Me 组合与变体选择符）。
// 注释：不能用 Sk（含可见 ASCII '^' 与 '`'）；肤色修饰符 U+1F3FB–U+1F3FF 若需剥离单独列区间。
func onlyInvisible(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || r == '\u200d' {
			continue
		}
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
			continue
		}
		return false
	}
	return true
}
