package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/maint"
	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// configDump 一次调用给出"整个记忆系统的现状"（给 GUI / 脚本用）。
//
// 为什么要有这个命令：GUI 不该去解析 CLI 的文本输出，也不该自己拼十几个命令的结果。
// 它需要**一个稳定 schema 的快照**：档位、能力清单（含开关与配置项）、各层数据量、
// 健康度、保鲜状态。字段名与顺序都当契约用（SnapshotVersion 变了才算 breaking）。
type configDump struct {
	SnapshotVersion int    `json:"snapshot_version"`
	GeneratedAt     int64  `json:"generated_at"`
	DB              string `json:"db"`
	Schema          int    `json:"schema"`
	Tier            string `json:"tier"`
	TierOverridden  bool   `json:"tier_overridden"` // 是否被 MNEMO_TIER 临时覆盖

	Counts struct {
		Sessions   int `json:"sessions"`
		Events     int `json:"events"`
		Notes      int `json:"notes"`
		Pending    int `json:"notes_pending"`
		Pages      int `json:"pages"`
		PagesStale int `json:"pages_stale"`
		Docs       int `json:"docs"`
		DocChunks  int `json:"doc_chunks"`
		Vectors    int `json:"vectors"`
	} `json:"counts"`

	Capabilities []capView        `json:"capabilities"`
	Config       []modelcfg.Field `json:"config"`
	Maintenance  struct {
		Enabled   bool   `json:"enabled"`
		IntervalS int64  `json:"interval_s"`
		LastAt    int64  `json:"last_at"`
		LastNote  string `json:"last_note"`
		Due       bool   `json:"due"`
		Reason    string `json:"reason"`
		Status    string `json:"status"`
	} `json:"maintenance"`
}

// capView 一个能力在 GUI 上要显示的信息（开关 + 档位可用性 + 配置项 + 是否缺配置）。
type capView struct {
	Key        string   `json:"key"`
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	Enabled    bool     `json:"enabled"`
	Available  bool     `json:"available"`        // 当前档位下能不能用
	NeedsPro   bool     `json:"needs_pro"`        // 这项能力是否只在 pro 档（含不调模型的写路径）
	Killed     bool     `json:"killed,omitempty"` // 被 MNEMO_CAP_<KEY>=0 关掉
	NeedsModel bool     `json:"needs_model"`      // 这项能力是否真的要调模型
	Fields     []string `json:"fields,omitempty"`
	Missing    []string `json:"missing,omitempty"` // 缺哪些配置才能用
	Note       string   `json:"note,omitempty"`
}

func configCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "config",
		Short: "配置快照：一次拿到整机状态（给 GUI / 脚本用）",
	}
	c.AddCommand(configDumpCmd())
	c.AddCommand(configWeightsCmd())
	return c
}

func configDumpCmd() *cobra.Command {
	var dbPath string
	var format string
	c := &cobra.Command{
		Use:   "dump",
		Short: "输出整机状态快照（JSON，字段名是契约）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDBReadOnly(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			s := buildConfigDump(db)

			if format == "json" || format == "" {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(s)
			}
			// 文本形态只给个摘要（真要看细节用 JSON 或 mnemo model ls / doctor）
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "档位 %s · schema v%d · 会话 %d / 事件 %d / 笔记 %d（待定 %d）/ 页 %d（stale %d）/ 文档 %d 文件 %d 段\n",
				s.Tier, s.Schema, s.Counts.Sessions, s.Counts.Events, s.Counts.Notes, s.Counts.Pending,
				s.Counts.Pages, s.Counts.PagesStale, s.Counts.Docs, s.Counts.DocChunks)
			fmt.Fprintf(out, "%s\n", s.Maintenance.Status)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&format, "format", "json", "输出格式：json|text")
	return c
}

// buildConfigDump 组装整机状态快照（`config dump` 与 GUI 的 /api/overview 共用）。
//
// 为什么抽成函数：字段名是契约，界面那边直嵌同一个结构体（ui_view.go 的 uiOverview）。
// 两份组装逻辑必然分叉，而分叉正是"界面显示已开启、实际没生效"这类 bug 的来源。
func buildConfigDump(db *store.DB) configDump {
	s := configDump{
		SnapshotVersion: 1,
		GeneratedAt:     time.Now().UnixMilli(),
		DB:              db.Path(),
		Schema:          store.SchemaVersion,
	}
	t := tier.Resolve(db.Tier())
	s.Tier = string(t)
	_, s.TierOverridden = os.LookupEnv("MNEMO_TIER")

	// 各层数据量（每一层都是 GUI 首页要显示的数字）
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&s.Counts.Sessions)
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&s.Counts.Events)
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM notes`).Scan(&s.Counts.Notes)
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE state='pending'`).Scan(&s.Counts.Pending)
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM pages`).Scan(&s.Counts.Pages)
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM pages WHERE stale=1`).Scan(&s.Counts.PagesStale)
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM session_vectors`).Scan(&s.Counts.Vectors)
	if st, err := db.DocStats(); err == nil {
		s.Counts.Docs = st.Docs
		s.Counts.DocChunks = st.Chunks
	}

	// 能力清单：**从 tier 与 modelcfg 读，不在 GUI 侧重复定义**。
	// 这条是给未来可视化界面的硬约束：配置逻辑只有一处事实源。
	fields := modelcfg.Fields(db)
	val := map[string]string{}
	for _, f := range fields {
		val[f.Key] = f.Value
	}
	for _, mc := range modelcfg.Caps(db) {
		v := capView{
			Key: mc.Key, Name: mc.Name, Kind: mc.Kind, Note: mc.Note,
			Enabled: mc.Enabled, NeedsPro: true, // Caps() 遍历的就是 tier.ProCaps()
			NeedsModel: mc.Kind == "model" || mc.Kind == "model-offline",
			Available:  tier.Allows(t, mc.Key), Killed: tier.Killed(mc.Key), Fields: mc.Fields,
		}
		for _, fk := range mc.Fields {
			if val[fk] == "" {
				v.Missing = append(v.Missing, fk)
			}
		}
		s.Capabilities = append(s.Capabilities, v)
	}
	s.Config = fields

	cfg := maint.LoadConfig(db)
	due, why := maint.Due(db, time.Now())
	s.Maintenance.Enabled = cfg.Enabled
	s.Maintenance.IntervalS = int64(cfg.Interval / time.Second)
	s.Maintenance.LastAt = maint.LastRun(db)
	s.Maintenance.LastNote = maint.LastNote(db)
	s.Maintenance.Due = due
	s.Maintenance.Reason = why
	s.Maintenance.Status = maint.Status(db, time.Now())
	return s
}
