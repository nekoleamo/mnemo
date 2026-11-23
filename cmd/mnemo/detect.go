package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nekoleamo/mnemo/internal/detect"
	"github.com/nekoleamo/mnemo/internal/store"
)

// autodetectOff 是否关掉源自动探测（`MNEMO_AUTODETECT=0`）。
//
// 单测必须关掉：测试库里没有源时，自动探测会把开发机上真实的 ~/.pi 会话
// 登记进临时库，然后维护开始索引几百个会话 —— 慢、且与测试无关。
func autodetectOff() bool {
	v := strings.TrimSpace(os.Getenv("MNEMO_AUTODETECT"))
	return v == "0" || strings.EqualFold(v, "off") || strings.EqualFold(v, "false")
}

// ensureDetectedSources 首次使用时探测并登记采集源，返回这次新登记的 id。
//
// 只在**库里一个源都没有**时探测：已经登记过（含用户显式 init --pi-root 指定过）
// 就不再插手，避免把"我故意只采 claude"的用户改回去。
func ensureDetectedSources(db *store.DB, out io.Writer) ([]string, error) {
	if autodetectOff() {
		return nil, nil
	}
	srcs, err := db.SourcesAll()
	if err != nil {
		return nil, err
	}
	if len(srcs) > 0 {
		return nil, nil
	}
	var added []string
	for _, h := range detect.Existing() {
		if err := db.UpsertSource(store.Source{ID: h.ID, Kind: h.Kind, Root: h.Root}); err != nil {
			return added, err
		}
		added = append(added, h.ID)
		if out != nil {
			fmt.Fprintf(out, "自动登记采集源：%s（%s）\n", h.Label, h.Root)
		}
	}
	if out != nil && len(added) == 0 {
		fmt.Fprintln(out, "没探测到已知 harness 的会话目录（可用 mnemo init --pi-root/--claude-root 指定）")
	}
	return added, nil
}
