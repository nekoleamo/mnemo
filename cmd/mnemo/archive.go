package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// MNEMO_ARCHIVE_DAYS / KEEP 的默认值：只归档很久以前的失效结论，最近的留着人工复查。
func archiveDays() int {
	n := envIntDefault("MNEMO_ARCHIVE_DAYS", 180)
	if n < 1 {
		n = 1
	}
	return n
}

func archiveKeep() int {
	n := envIntDefault("MNEMO_ARCHIVE_KEEP", 50)
	if n < 0 {
		n = 0
	}
	return n
}

// archiveCmd 体积归档（P7）：把过期的失效结论（rejected/superseded）搬出主表，
// 原始 events / sessions / facts 一律不动；默认 dry-run，可恢复到原表。
func archiveCmd() *cobra.Command {
	var dbPath, restore string
	var apply, jsonOut bool
	var days, keep int
	c := &cobra.Command{
		Use:   "archive",
		Short: "体积归档：把过期失效结论搬出主表（默认 dry-run；可 --restore 恢复）",
		Long: `体积归档（P7）：

  候选 = state 为 rejected / superseded、updated_at 早于 MNEMO_ARCHIVE_DAYS（默认 180）
         的笔记，保留最近 MNEMO_ARCHIVE_KEEP（默认 50）条不动。
  默认 dry-run：只报告库体积、候选条数与预计回收字节，不写库。
  --apply      把候选写成 <库目录>/archive/notes-<时间>.jsonl 并从主表删除（可恢复）。
  --restore f  把归档文件里的笔记写回（尽量保留原 id）。

**原始 events / sessions / facts 不动** —— 归档只针对结论层里已失效的笔记。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			if restore != "" {
				f, err := os.Open(restore)
				if err != nil {
					return err
				}
				defer f.Close()
				sc := bufio.NewScanner(f)
				sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
				var restored, failed int
				for sc.Scan() {
					line := sc.Text()
					if line == "" {
						continue
					}
					var n store.Note
					if err := json.Unmarshal([]byte(line), &n); err != nil {
						failed++
						continue
					}
					if _, err := db.RestoreNote(n); err != nil {
						failed++
						continue
					}
					restored++
				}
				if err := sc.Err(); err != nil {
					return err
				}
				fmt.Fprintf(out, "已恢复 %d 条笔记（失败 %d 条）← %s\n", restored, failed, restore)
				return nil
			}

			if !cmd.Flags().Changed("days") {
				days = archiveDays()
			}
			if !cmd.Flags().Changed("keep") {
				keep = archiveKeep()
			}
			cands, err := db.ArchiveCandidates(days, keep)
			if err != nil {
				return err
			}
			size, _, _ := db.Stat()
			var reclaim int
			for _, n := range cands {
				reclaim += len(n.Text) + 256
			}
			if jsonOut {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"db_bytes": size, "days": days, "keep": keep,
					"candidates": len(cands), "reclaim_bytes": reclaim, "applied": apply,
				})
			}
			fmt.Fprintf(out, "库 %s（%.1f MB）· 归档候选 %d 条（天数 %d · 保留最近 %d 条）· 预计回收 %d B\n",
				dbPath, float64(size)/(1<<20), len(cands), days, keep, reclaim)
			if len(cands) == 0 {
				fmt.Fprintln(out, "没有可归档的候选（原始 events/sessions/facts 不动）")
				return nil
			}
			if !apply {
				fmt.Fprintln(out, "（dry-run，未写库；确认后加 --apply 归档；`mnemo archive --restore <归档文件>` 可恢复）")
				return nil
			}
			dir := filepath.Join(filepath.Dir(dbPath), "archive")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			path := filepath.Join(dir, fmt.Sprintf("notes-%s.jsonl", time.Now().Format("20060102-150405")))
			f, err := os.Create(path)
			if err != nil {
				return err
			}
			defer f.Close()
			for _, n := range cands {
				b, err := json.Marshal(n)
				if err != nil {
					return err
				}
				if _, err := f.Write(append(b, '\n')); err != nil {
					return err
				}
			}
			if err := f.Sync(); err != nil {
				return err
			}
			var removed int
			for _, n := range cands {
				ok, err := db.DeleteNote(n.ID)
				if err != nil {
					return fmt.Errorf("删除 #%d 失败（归档文件已保留在 %s，可 --restore 恢复）: %w", n.ID, path, err)
				}
				if ok {
					removed++
				}
			}
			fmt.Fprintf(out, "已归档 %d 条 → %s（恢复：mnemo archive --restore %s）\n", removed, path, path)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&apply, "apply", false, "真的归档（默认只 dry-run）")
	c.Flags().StringVar(&restore, "restore", "", "把归档文件里的笔记恢复回主表")
	c.Flags().IntVar(&days, "days", 0, "只归档 updated_at 早于多少天的失效结论（默认 MNEMO_ARCHIVE_DAYS=180）")
	c.Flags().IntVar(&keep, "keep", 0, "最近多少条失效结论留在主表（默认 MNEMO_ARCHIVE_KEEP=50）")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON 输出")
	return c
}
