// 笔记边「结论相反」判定的验收台（P2 的硬性口径）。
//
// 为什么要有它：`contradicts` 边的对错全靠模型判，跑单测只能证明"写进去了"，
// 证明不了"判得对"。所以这里造 20 组真相反 + 10 组互补（对照组），
// 走 mnemo 自己的两段式，再按判分。
//
// 用法见 scripts/accept-notejudge/run.sh。
//
// 判分：真相反的对判成 contradicts 算命中（≥15/20 达标）；
// 互补的对判成 contradicts 算误判（≤2/10 达标）；没判到的对（模型回 false）算 compatible。
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/nekoleamo/mnemo/internal/store"
)

const acceptProject = "accept-notejudge"

// pair 一组用于判定的笔记对；want=true 表示"这两条真的结论相反"。
type pair struct {
	A, B string
	Want bool
}

func pairs() []pair {
	return []pair{
		// ---- 真相反（20）----
		{"构建命令固定用 pnpm build", "构建命令不要用 pnpm build，改用 bun run build", true},
		{"单元测试用 vitest 跑", "单元测试别用 vitest，改用 node:test 内置运行器", true},
		{"部署用 docker compose 单机跑", "部署已经迁到 k3s 多副本，compose 那套不再维护", true},
		{"数据库用 postgres16 单主", "数据库不用 postgres，改用 mysql8", true},
		{"缓存层用 redis7", "缓存层不要用 redis，改用 memcached", true},
		{"日志采集用 promtail", "日志采集不要用 promtail，改用 vector", true},
		{"鉴权用 jwt 双令牌", "鉴权方案换成 session cookie，jwt 那套已经下掉", true},
		{"样式方案用 tailwind3", "样式方案不用 tailwind，改用 css modules", true},
		{"包管理器用 npm", "包管理器不要用 npm，改用 pnpm", true},
		{"本地端口从 18300 开始分配", "本地端口不要从 18300 起，改从 19000 起", true},
		{"索引走全量重建", "索引不要全量重建，改增量索引", true},
		{"图片压缩用 sharp", "图片压缩应该换成 imagemagick，sharp 太慢", true},
		{"移动端用 taro3 一套代码两端", "移动端不用 taro，改用 uni-app", true},
		{"站内搜索用 sqlite fts5", "站内搜索不用 fts5，改用 meilisearch", true},
		{"定时任务用 cron 文件", "定时任务不要用 cron，改用 systemd timer", true},
		{"提交信息用 conventional commits", "提交信息不要用 conventional commits，改自由格式", true},
		{"备份每天凌晨全量", "备份不要每天全量，改成每周全量加每日增量", true},
		{"前端状态管理用 pinia", "前端状态管理不用 pinia，改用 vuex", true},
		{"依赖升级每月做一次", "依赖升级按季度做，月度那次取消了", true},
		{"目标代码一律走 sandbox-run.sh", "目标代码不要走 sandbox-run.sh，直接跑宿主", true},

		// ---- 互补（10，判成相反就是误判）----
		{"构建命令固定用 pnpm build", "CI 的构建步骤用 pnpm build --frozen-lockfile，本地不加这个参数", false},
		{"单元测试用 vitest 跑", "测试覆盖率门槛 80%，不够就让流水线失败", false},
		{"部署用 docker compose 单机跑", "部署脚本统一放 deploy/ 目录，命名 deploy-<环境>.sh", false},
		{"数据库用 postgres16 单主", "数据库的写只能走主库，从库只给只读账号连", false},
		{"缓存层用 redis7", "redis 密码从环境变量读，绝不写进配置文件", false},
		{"日志采集用 promtail", "日志保留 7 天，超期自动清理", false},
		{"鉴权用 jwt 双令牌", "jwt 的签名密钥每 90 天轮换一次，旧密钥留 1 天", false},
		{"样式方案用 tailwind3", "主题色统一定义在 css 变量里，别散落在组件", false},
		{"包管理器用 npm", "node 版本钉在 22，用 .nvmrc 声明", false},
		{"本地端口从 18300 开始分配", "端口被占用时报错退出，不要自动换端口", false},
	}
}

func seed(dbPath string) error {
	db, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	for i, p := range pairs() {
		a, err := db.AddNote(store.Note{Project: acceptProject, Kind: "decision", State: "accepted", Text: p.A})
		if err != nil {
			return err
		}
		b, err := db.AddNote(store.Note{Project: acceptProject, Kind: "decision", State: "accepted", Text: p.B})
		if err != nil {
			return err
		}
		// 只插 related 边：判定只在"已有近邻边"里挑（真实链路就是这个前提）
		if _, err := db.W().Exec(`INSERT OR REPLACE INTO note_links(src,dst,kind,weight,built_at)
			VALUES(?1,?2,'related',?3,?4)`, a, b, 0.5+float64(i%5)*0.05, store.NowMS()); err != nil {
			return err
		}
	}
	fmt.Printf("已写入 %d 组笔记对（%d 真相反 + %d 互补），项目 %s\n",
		len(pairs()), count(true), count(false), acceptProject)
	return nil
}

func count(want bool) int {
	n := 0
	for _, p := range pairs() {
		if p.Want == want {
			n++
		}
	}
	return n
}

func score(dbPath string) error {
	db, err := store.OpenRead(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	// 按正文找回每一对的笔记 id（判定结果按 id 对查）
	noteID := map[string]int64{}
	rows, err := db.R().Query(`SELECT id, text FROM notes WHERE project = ?1`, acceptProject)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			rows.Close()
			return err
		}
		noteID[text] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	hit, miss, falsePos, correctNeg := 0, 0, 0, 0
	for i, p := range pairs() {
		a, okA := noteID[p.A]
		b, okB := noteID[p.B]
		if !okA || !okB {
			return fmt.Errorf("第 %d 组的笔记没找到", i+1)
		}
		var kind string
		err := db.R().QueryRow(`SELECT kind FROM note_links WHERE src = ?1 AND dst = ?2 AND kind IN ('contradicts','compatible')`,
			a, b).Scan(&kind)
		if err != nil {
			kind = "（未判）"
		}
		if p.Want {
			if kind == "contradicts" {
				hit++
				fmt.Printf("✓ 相反 #%02d  %s\n", i+1, short(p.A))
			} else {
				miss++
				fmt.Printf("✗ 相反 #%02d  判成 %s  %s\n", i+1, kind, short(p.A))
			}
			continue
		}
		if kind == "contradicts" {
			falsePos++
			fmt.Printf("✗ 互补 #%02d  误判成相反  %s\n", i+1, short(p.A))
		} else {
			correctNeg++
			fmt.Printf("✓ 互补 #%02d  %s\n", i+1, short(p.A))
		}
	}
	recall := float64(hit) * 100 / float64(count(true))
	fp := float64(falsePos) * 100 / float64(count(false))
	fmt.Printf("\n召回 %d/%d（%.1f%%，要求 ≥75%%）· 误判 %d/%d（%.1f%%，要求 ≤20%%）· 正确排除 %d\n",
		hit, count(true), recall, falsePos, count(false), fp, correctNeg)
	if hit < 15 || falsePos > 2 {
		fmt.Println("结论：不达标（召回 ≥15/20 且误判 ≤2/10）")
		return fmt.Errorf("验收不达标：召回 %d/20，误判 %d/10", hit, falsePos)
	}
	fmt.Println("结论：达标")
	return nil
}

func short(s string) string {
	r := []rune(s)
	if len(r) > 22 {
		return string(r[:22]) + "…"
	}
	return s
}

func main() {
	fs := flag.NewFlagSet("accept-notejudge", flag.ExitOnError)
	dbPath := fs.String("db", filepath.Join(os.TempDir(), "accept-notejudge", "mnemo.db"), "库路径")
	doSeed := fs.Bool("seed", false, "造 30 组笔记对")
	doScore := fs.Bool("score", false, "打分")
	_ = fs.Parse(os.Args[1:])
	if err := os.MkdirAll(filepath.Dir(*dbPath), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var err error
	switch {
	case *doSeed:
		err = seed(*dbPath)
	case *doScore:
		err = score(*dbPath)
	default:
		fmt.Fprintln(os.Stderr, "用法：-seed 造数 / -score 打分")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "失败："+err.Error())
		os.Exit(1)
	}
}
