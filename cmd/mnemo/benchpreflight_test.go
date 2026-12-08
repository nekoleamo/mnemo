package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPreflightSnapshotVerdict 活库必须被拦：这是三条纪律里最容易被跳过的一条。
//
// 判据按可信度排：有名片（`.snapshot`）> 在临时目录里 > 有活库证据（维护锁 / 未 checkpoint 的 WAL）。
// 测试里把 tempRoot 指到一个不存在的目录，模拟"这份库不在临时目录下"。
func TestPreflightSnapshotVerdict(t *testing.T) {
	dir := t.TempDir() // 路径本身在 t.TempDir() 下，但 tempRoot 传别的 → 相当于"不在临时目录"
	dbPath := filepath.Join(dir, "live.db")
	if err := os.WriteFile(dbPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// ① 没有任何活库证据 → 放行（"没有迹象"不等于"是快照"，但不该误拦）
	if ok, detail := snapshotVerdictIn(dbPath, "/nonexistent-root"); !ok {
		t.Fatalf("没有活库证据时不该拦：%s", detail)
	}

	// ② 有维护锁 → 活库，必须拦，并给出可执行的修法
	if err := os.WriteFile(dbPath+".maint.lock", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, detail := snapshotVerdictIn(dbPath, "/nonexistent-root")
	if ok {
		t.Fatalf("有维护锁就是活库，必须拦：%s", detail)
	}
	if !strings.Contains(detail, "db backup") {
		t.Fatalf("拦截文案要给修法（db backup）：%s", detail)
	}

	// ③ 有 .snapshot 名片 → 放行（哪怕同时还有维护锁：名片优先级最高）
	if err := os.WriteFile(dbPath+".snapshot", []byte(`{"at":1796500000000,"from":"/x","schema":20}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, detail := snapshotVerdictIn(dbPath, "/nonexistent-root"); !ok {
		t.Fatalf("带名片的就是快照：%s", detail)
	}
}

// TestPreflightLoadVerdict 机器忙时必须拦：重排是失败放行的，忙的时候整批超时降级，
// 评测只会看到"分数掉了"（实测 paraphrase 23/25/27 → 20/24/27、p95 649ms）。
func TestPreflightLoadVerdict(t *testing.T) {
	// 读不到负载时这条细则不再是 OK（否则闸门静默失效）—— 那种环境下没得测，跳过
	if _, err := loadAvg1(); err != nil {
		t.Skipf("这台机器读不到负载（%v），跳过阈值测试", err)
	}
	// 阈值取 -1：任何负载都超线（不依赖测试机此刻忙不忙）
	if it := loadVerdict(-1); it.OK {
		t.Fatalf("阈值 -1 时任何负载都该拦：%+v", it)
	}
	// 阈值极大 → 放行
	if it := loadVerdict(1e9); !it.OK {
		t.Fatalf("阈值极大时不该拦：%+v", it)
	}
}

// TestPreflightRerankVerdict 两种坏环境：远端地址没开外发 / 配了地址但探活失败。
func TestPreflightRerankVerdict(t *testing.T) {
	t.Run("远端未开外发", func(t *testing.T) {
		t.Setenv("MNEMO_RERANK_URL", "http://example.invalid/rerank")
		t.Setenv("MNEMO_RERANK_REMOTE", "")
		ok, detail := rerankVerdict()
		if ok {
			t.Fatalf("远端地址 + 没开 REMOTE 必须拦：%s", detail)
		}
		if !strings.Contains(detail, "MNEMO_RERANK_REMOTE") {
			t.Fatalf("要指出缺的那个开关：%s", detail)
		}
	})
	t.Run("探活失败", func(t *testing.T) {
		t.Setenv("MNEMO_RERANK_URL", "http://127.0.0.1:1/rerank") // 本机但没人监听
		t.Setenv("MNEMO_RERANK_REMOTE", "")
		ok, detail := rerankVerdict()
		if ok {
			t.Fatalf("探活失败必须拦（否则重排静默放行、数字不可归因）：%s", detail)
		}
	})
	t.Run("没配地址", func(t *testing.T) {
		t.Setenv("MNEMO_RERANK_URL", "")
		t.Setenv("MNEMO_RERANK_REMOTE", "")
		ok, detail := rerankVerdict()
		if !ok || !strings.Contains(detail, "未启用") {
			t.Fatalf("没配重排不算错（base 档零模型）：%v %s", ok, detail)
		}
	})
	t.Run("开关开着却没地址", func(t *testing.T) {
		t.Setenv("MNEMO_RERANK_URL", "")
		t.Setenv("MNEMO_RERANK_REMOTE", "1")
		if ok, _ := rerankVerdict(); ok {
			t.Fatal("REMOTE=1 但没地址：口径不清，必须拦")
		}
	})
}

// TestPreflightConcurrentLock 同一个库不许并发评测（两份数字都不可信）。
func TestPreflightConcurrentLock(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bench.db")
	first, release := acquireBenchLock(dbPath)
	if !first.OK {
		t.Fatalf("第一次应当拿到锁：%+v", first)
	}
	if release == nil {
		t.Fatal("拿到锁时要返回释放函数")
	}
	second, rel2 := acquireBenchLock(dbPath)
	if second.OK {
		t.Fatalf("第二个评测必须被拒：%+v", second)
	}
	if rel2 != nil {
		t.Fatal("被拒时不该返回释放函数")
	}
	release()
	if _, err := os.Stat(dbPath + ".bench.lock"); !os.IsNotExist(err) {
		t.Fatal("释放后锁文件应删掉")
	}
	third, rel3 := acquireBenchLock(dbPath)
	if !third.OK {
		t.Fatalf("释放后应能重新拿到：%+v", third)
	}
	if rel3 != nil {
		rel3()
	}
}

// TestPreflightStaleLock 残留锁自动接管：评测被 Ctrl-C 打断是常态，不能永久堵住。
func TestPreflightStaleLock(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stale.db")
	// 2 小时前的锁（时间戳在文件内容里；本用例走 at 分支，不看 mtime）
	old := fmt.Sprintf("pid=999999\nat=%d\n", time.Now().Add(-3*time.Hour).Unix())
	if err := os.WriteFile(dbPath+".bench.lock", []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	it, release := acquireBenchLock(dbPath)
	if !it.OK {
		t.Fatalf("超过 2 小时的残留锁应被接管：%+v", it)
	}
	if release != nil {
		release()
	}
}

// TestPreflightStaleLockNoPID 老版本/半截锁文件（没有 pid）：只能按 mtime 判残留。
//
// 以前的用例锁里总有 pid，于是 "pid<=0 → 看 mtime" 那段零覆盖（2026-12-08 审查）。
func TestPreflightStaleLockNoPID(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "halfwritten.db")
	lock := dbPath + ".bench.lock"
	if err := os.WriteFile(lock, []byte("at=0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// mtime 在 2 小时内：不能接管（可能是刚写到一半的活锁）
	if it, _ := acquireBenchLock(dbPath); it.OK {
		t.Fatalf("新鲜的半截锁不该被接管：%+v", it)
	}
	// mtime 做旧 3 小时：接管
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	it, release := acquireBenchLock(dbPath)
	if !it.OK {
		t.Fatalf("mtime 超过 2 小时的半截锁应被接管：%+v", it)
	}
	if release != nil {
		release()
	}
}
