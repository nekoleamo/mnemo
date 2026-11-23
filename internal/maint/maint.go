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

	"github.com/nekoleamo/mnemo/internal/store"
)

// meta 键。
const (
	metaLastAt   = "maint_last_at"     // 上次维护完成时间（毫秒）
	metaLastNote = "maint_last_result" // 上次维护的一句话结果（给人看）
	metaInterval = "maint_interval_ms" // 间隔（毫秒），默认 30 分钟
	metaEnabled  = "maint_enabled"     // 1 = 允许自动保鲜（默认 1）
)

// DefaultInterval 默认维护间隔：30 分钟。
//
// 为什么不是更短：增量索引实测 1.1 s（含 3 个新会话），30 分钟内新会话通常个位数，
// 再短就是白花钱（每小时 120 次磁盘扫描）；为什么不更长：一次对话可能持续半小时，
// 更长会让"今天刚聊的事"在当轮就想不起来。
const DefaultInterval = 30 * time.Minute

// LockStale 已废弃：锁改成内核锁后，持有者进程死掉即自动释放，不需要超时抢占。
//
// 保留常量是为了兼容老的诊断输出与测试引用；新代码不要依赖它。
const LockStale = 10 * time.Minute

// Config 维护配置（meta 优先，环境变量可覆盖）。
type Config struct {
	Enabled  bool
	Interval time.Duration
}

// LoadConfig 读 meta + 环境变量。
//
// 环境变量：`MNEMO_MAINT=0` 关掉（本机/CI 用），`MNEMO_MAINT_INTERVAL=10m` 改间隔。
func LoadConfig(db *store.DB) Config {
	c := Config{Enabled: true, Interval: DefaultInterval}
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
	return c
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
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL`).Scan(&sessions); err != nil || sessions == 0 {
		// 没有会话分两种：
		//   - 一个源都没登记 → 真的没东西可索引，不跑（首次使用由 ensureDetectedSources 登记）；
		//   - 有源但 0 会话 → 首索引没跑过。这恰恰是"只配了 MCP"的用户，必须跑，
		//     否则他永远拿到空库（P0-2）。
		var srcs int
		_ = db.R().QueryRow(`SELECT COUNT(*) FROM sources WHERE enabled = 1`).Scan(&srcs)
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

// Status 一行状态（doctor / inject --verbose 用）。
func Status(db *store.DB, now time.Time) string {
	cfg := LoadConfig(db)
	last := LastRun(db)
	if !cfg.Enabled {
		return "自动保鲜：关（MNEMO_MAINT=0）"
	}
	if last == 0 {
		return fmt.Sprintf("自动保鲜：开（间隔 %s，从没跑过）", cfg.Interval)
	}
	age := now.Sub(time.UnixMilli(last)).Round(time.Second)
	due, _ := Due(db, now)
	state := "未到期"
	if due {
		state = "待运行（下次用 mnemo 时自动跑）"
	}
	return fmt.Sprintf("自动保鲜：开（间隔 %s，上次 %s 前，%s）", cfg.Interval, age, state)
}
