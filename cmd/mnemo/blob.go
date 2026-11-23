package main

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// blobCmd 读回某个事件的完整原文。
// 召回只给 480 B 切片，超过 InlineMax 的文本正文都在 event_blobs 里；
// 没有这条入口，"写得进读不出"，超长 tool 输出就成了死数据。
func blobCmd() *cobra.Command {
	var (
		dbPath  string
		eventID int64
		maxOut  int
	)
	c := &cobra.Command{
		Use:   "blob --event <id>",
		Short: "读回某个事件的完整原文（event_blobs，按 codec 解压）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if eventID <= 0 {
				return errors.New("--event 必填（事件 id 可从 recall --json 的 event_id 取）")
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			text, outOfLine, err := eventFullText(db, eventID)
			if err != nil {
				return err
			}
			if !outOfLine {
				fmt.Fprintf(cmd.ErrOrStderr(), "（内联：全文 ≤ %d B，未外置）\n", store.InlineMax)
			}
			if maxOut > 0 && len(text) > maxOut {
				fmt.Fprintf(cmd.ErrOrStderr(), "（截断到 %d B，原文 %d B）\n", maxOut, len(text))
				text = store.TruncateUTF8(text, maxOut)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintln(out, text)
			return nil
		},
	}
	c.Flags().Int64Var(&eventID, "event", 0, "事件 id（recall --json 里的 event_id）")
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().IntVar(&maxOut, "max-bytes", 0, "输出上限字节数（0 = 全文）")
	return c
}

// eventFullText 取事件的完整原文：外置 blob 优先，没有外置行就回内联列。
//
// 为什么抽成函数：GUI 的「读全文」链接与 `mnemo blob --event` 必须是同一份逻辑。
// 两边各拼一套的话，迟早有一边只记得查 event_blobs 或只记得查 events ——
// 而这两处的内容是**互斥**的（超长正文外置、短文本内联），漏一半就等于读不出。
func eventFullText(db *store.DB, eventID int64) (text string, outOfLine bool, err error) {
	t, err := db.BlobText(eventID)
	switch {
	case err == nil:
		return t, true, nil
	case errors.Is(err, sql.ErrNoRows):
		if e := db.R().QueryRow(`SELECT text FROM events WHERE id = ?1`, eventID).Scan(&t); e != nil {
			return "", false, fmt.Errorf("事件 %d 不存在: %w", eventID, e)
		}
		return t, false, nil
	default:
		return "", false, fmt.Errorf("读外置全文: %w", err)
	}
}
