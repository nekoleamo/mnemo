package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// 活库守卫：**在活库上量绝对值等于没量**。
//
// 依据（2026-12-01）：数字一旦离开"同一份快照 + 同一个档位"就没有可比性。
// 后台 maintain 会重建页/卡、当前会话还在往库里涨，活库上量出来的数过一周就不是一批；
// 而当天的"0.91 vs 0.95"后来查实是**档位差**（multi-pages R@8 base 0.95 / pro 0.91），
// 不是活库与快照的差 —— 两件事都在说：量数必须钉死库与档位，否则人会把偏差当回归。
//
// 判据只看"有没有人在写这个库"，不猜用途：
//   - `<库>.maint.lock` 存在  ⇒ mnemo 的后台保鲜管着它（活库的强证据）
//   - `<库>-wal` 非空        ⇒ 有未 checkpoint 的写入（活库，或 cp 出来的脏副本）
//   - 与默认库是同一个文件   ⇒ 不带 --db 的命令（含 harness 钩子）写的就是它
//
// 一条豁免：**落在临时目录里的库按快照对待**（不硬拦）。文档 §0 的量数配方是
// `export MNEMO_DB=/tmp/snap.db`，测试库也在 t.TempDir() 下；把这类路径拦下来只会
// 教会人无脑加 --allow-live，守卫就废了。活库在现实中是持久路径（仓库 / ~/.mnemo）。

// liveGuardTempRoot 临时目录根。变量而不是常量：测试要能把这条豁免关掉。
var liveGuardTempRoot = os.TempDir()

// underTempRoot path 是否落在临时目录下。
func underTempRoot(path string) bool {
	root, err := filepath.Abs(liveGuardTempRoot)
	if err != nil {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// snapshotMarker 快照的"冻结名片"：`mnemo db backup` 写它，守卫读它。
//
// 为什么靠侧写文件而不是猜路径：留存的快照（~/.mnemo/weekly-snap/）不是临时目录，
// 而它的 -wal 可能非空（上一轮 eval 打完没清），光看 WAL 会把"复现上周的数"误拦。
// 让快照自己声明"我是快照"，守卫就能精确放行，人也不用背 --allow-live。
type snapshotMarker struct {
	At     int64  `json:"at"`     // 冻结时刻（ms）
	From   string `json:"from"`   // 源库路径
	Schema int    `json:"schema"` // schema 版本（与库对不上说明两边二进制不同）
}

func snapshotMarkerPath(dbPath string) string { return filepath.Clean(dbPath + ".snapshot") }

// writeSnapshotMarker 给刚做出来的快照写一张名片（写不进去不致命：只是少了标记）。
func writeSnapshotMarker(dst, src string, schema int) error {
	b, err := json.Marshal(snapshotMarker{At: time.Now().UnixMilli(), From: src, Schema: schema})
	if err != nil {
		return err
	}
	return os.WriteFile(snapshotMarkerPath(dst), append(b, '\n'), 0o644)
}

// readSnapshotMarker 读快照名片（不是快照就返回 ok=false）。
func readSnapshotMarker(dbPath string) (snapshotMarker, bool) {
	b, err := os.ReadFile(snapshotMarkerPath(dbPath))
	if err != nil {
		return snapshotMarker{}, false
	}
	var m snapshotMarker
	if json.Unmarshal(b, &m) != nil || m.At <= 0 {
		return snapshotMarker{}, false
	}
	return m, true
}

// liveDBEvidence 返回"这个库是活库"的证据（非空就要 --allow-live）。
func liveDBEvidence(dbPath string) []string {
	var out []string
	lock := filepath.Clean(dbPath + ".maint.lock")
	if fi, err := os.Stat(lock); err == nil && !fi.IsDir() {
		out = append(out, fmt.Sprintf("有后台维护锁 %s（%s 动过）",
			filepath.Base(lock), fi.ModTime().Format("01-02 15:04")))
	}
	wal := filepath.Clean(dbPath + "-wal")
	if fi, err := os.Stat(wal); err == nil && fi.Size() > 0 {
		out = append(out, fmt.Sprintf("有 %d B 未 checkpoint 的 WAL（正在被写，或不是 VACUUM INTO 快照）", fi.Size()))
	}
	def := defaultDB()
	if sameFile(dbPath, def) {
		via := ""
		if real, err := filepath.EvalSymlinks(def); err == nil && filepath.Clean(real) != filepath.Clean(def) {
			via = "（软链 → " + real + "）"
		}
		out = append(out, "就是默认库 "+def+via)
	}
	return out
}

// guardLiveDB 评测（bench eval / bench inject）前的守卫。
func guardLiveDB(cmd *cobra.Command, dbPath string, allowLive bool) error {
	if underTempRoot(dbPath) {
		return nil // 临时目录 = 快照/测试库的地盘，不拦（文档 §0 的量数配方就落在这里）
	}
	if m, ok := readSnapshotMarker(dbPath); ok {
		fmt.Fprintf(cmd.ErrOrStderr(), "ℹ 快照：%s 冻结自 %s（schema v%d）—— 数字只跟同一份快照比\n",
			time.UnixMilli(m.At).Format("01-02 15:04"), m.From, m.Schema)
		return nil
	}
	ev := liveDBEvidence(dbPath)
	if len(ev) == 0 {
		return nil
	}
	msg := "⚠ 这是活库：" + strings.Join(ev, "；") +
		"\n   后台维护会重建页/卡、当前会话还在涨 ⇒ 同一份库过一周就不是一批数了。" +
		"\n   另外记住：**同一套集换个档位也能差 0.04**（multi-pages R@8 base 0.95 / pro 0.91）"
	if !allowLive {
		return fmt.Errorf("%s\n   先冻结快照：mnemo db backup --db %s --out /tmp/snap.db"+
			"\n   再用 --db /tmp/snap.db（或 MNEMO_DB=/tmp/snap.db）量；确实要量活库加 --allow-live", msg, dbPath)
	}
	fmt.Fprintln(cmd.ErrOrStderr(), msg+"\n   已给 --allow-live：这些数只当参考，别写进趋势/文档。")
	return nil
}
