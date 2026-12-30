package sources

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestRealCorpusIdempotent 真机语料：一次全量索引 + 一次增量索引 = 第二次一条不写、库摘要不变。
//
// 手动跑（默认跳过，几百 MB、一两分钟）：
//
//	MNEMO_AB=1 go test ./adapters/sources -run TestRealCorpusIdempotent -v -timeout 1800s
//
// （老 adapter 删掉之前，这个测试是「两份实现逐行对拍」；现在它守的是另一端：
// 同一份语料重复索引不该产生第二份事件，游标也不该漂。）
func TestRealCorpusIdempotent(t *testing.T) {
	if os.Getenv("MNEMO_AB") == "" {
		t.Skip("设 MNEMO_AB=1 才跑真机语料对拍")
	}
	home, _ := os.UserHomeDir()
	for _, id := range []string{"pi", "claude"} {
		root := ""
		switch id {
		case "pi":
			root = filepath.Join(home, ".pi", "agent", "sessions")
		case "claude":
			root = filepath.Join(home, ".claude", "projects")
		}
		if v := os.Getenv("MNEMO_AB_ROOT_" + strings.ToUpper(id)); v != "" {
			root = v
		}
		if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
			t.Logf("%s: 语料目录不存在，跳过（%s）", id, root)
			continue
		}
		t.Run(id, func(t *testing.T) {
			spec, ok := Get(id)
			if !ok {
				t.Fatalf("缺 %s.yaml", id)
			}
			db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.UpsertSource(store.Source{ID: id, Kind: "jsonl", Root: root}); err != nil {
				t.Fatal(err)
			}
			var c Cursor
			st1, err := (Adapter{Spec: spec, Root: root}).Index(db, &c)
			if err != nil {
				t.Fatal(err)
			}
			d1 := digest(t, db)
			st2, err := (Adapter{Spec: spec, Root: root}).Index(db, &c)
			if err != nil {
				t.Fatal(err)
			}
			d2 := digest(t, db)
			t.Logf("首次: files=%d sessions=%d events=%d bad=%d / %s", st1.Files, st1.Sessions, st1.Events, st1.BadLines, d1)
			t.Logf("二次: skip=%d events=%d read=%d / %s", st2.Skipped, st2.Events, st2.BytesRead, d2)
			if st2.Events != 0 || st2.BytesRead != 0 {
				t.Fatalf("增量索引不该再写事件：events=%d read=%d", st2.Events, st2.BytesRead)
			}
			if d1 != d2 {
				t.Fatalf("摘要变了\n%s -> %s", d1, d2)
			}
		})
	}
}

// digest 事件与会话的稳定摘要（按 hash 排序，逐行喂 sha256）。
func digest(t *testing.T, db *store.DB) string {
	t.Helper()
	h := sha256.New()
	q := `SELECT session_id, turn_idx, ts, role, kind, text, COALESCE(tool_name,''),
		COALESCE(path,''), COALESCE(exit_code,-999) FROM events ORDER BY hash`
	rows, err := db.R().Query(q)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		var sid, role, kind, text, tool, path string
		var turn, ts, exit int
		if err := rows.Scan(&sid, &turn, &ts, &role, &kind, &text, &tool, &path, &exit); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(h, "E|%s|%d|%d|%s|%s|%s|%s|%s|%d\n", sid, turn, ts, role, kind, text, tool, path, exit)
		n++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 events 失败（不能吞 rows.Err）：%v", err)
	}
	sess, err := db.R().Query(`SELECT id, COALESCE(project,''), COALESCE(cwd,''), started_at, ended_at,
		turn_count, COALESCE(title,'') FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	for sess.Next() {
		var id, proj, cwd, title string
		var started, ended int64
		var turns int
		if err := sess.Scan(&id, &proj, &cwd, &started, &ended, &turns, &title); err != nil {
			t.Fatal(err)
		}
		// 没有会话头的文件用「现在」当 started_at：两次运行必然差几十毫秒，摘要里抹掉这部分
		fmt.Fprintf(h, "S|%s|%s|%s|%s|%d|%d|%s\n", id, proj, cwd, maskNow(started), ended, turns, title)
		n++
	}
	if err := sess.Err(); err != nil {
		t.Fatalf("遍历 sessions 失败（不能吞 rows.Err）：%v", err)
	}
	return fmt.Sprintf("%d 行 / %s", n, hex.EncodeToString(h.Sum(nil))[:16])
}

// maskNow 把「刚刚」的时间戳抹成 NOW（只影响没有会话头的文件，与语义无关）。
func maskNow(ms int64) string {
	if ms > time.Now().Add(-time.Hour).UnixMilli() {
		return "NOW"
	}
	return strconv.FormatInt(ms, 10)
}
