package main

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// GUI 的「时间线」页：与 `mnemo timeline` 同一个 view-model 来源（store.Timeline）。
//
// 界面这边**不重写任何筛选逻辑**：since/until 的解析走 runTimelineRange 里那套
// （与 CLI 同一份 parse），分组与标签也在这里只做展示层的裁剪。

// uiTimelineDay 一天里的条目（模板里按天分段显示）。
type uiTimelineDay struct {
	Day   string          `json:"day"`
	Rows  []uiTimelineRow `json:"rows"`
	Count map[string]int  `json:"count"` // 各类条数（note/session/page）
}

// uiTimelineRow 一行。
type uiTimelineRow struct {
	Kind    string `json:"kind"` // note | session | page
	Label   string `json:"label"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Project string `json:"project,omitempty"`
	Meta    string `json:"meta,omitempty"`
	Href    string `json:"href,omitempty"` // 能跳的就给链接（页/会话）
	At      string `json:"at"`
}

// uiTimeline 页面数据。
type uiTimeline struct {
	Since   string          `json:"since"`
	Until   string          `json:"until"`
	Project string          `json:"project"`
	Per     int             `json:"per"`
	Days    []uiTimelineDay `json:"days"`
	Total   int             `json:"total"`
	Note    string          `json:"note,omitempty"`
	// 区间下拉（与 CLI 的 --since 用同一套写法：7d/30d 或绝对日期）
	SinceChoices []string `json:"since_choices"`
	SinceChoice  string   `json:"since_choice"`
}

// timelineVM 组时间线页数据（零模型，只读）。
func (s *uiServer) timelineVM(since, until, project string, per int) (uiTimeline, error) {
	now := time.Now()
	sinceMs, untilMs, err := timelineRange(since, until, now)
	if err != nil {
		return uiTimeline{}, fmt.Errorf("%w：%v", errUIBadRequest, err)
	}
	if per <= 0 || per > 200 {
		per = 20
	}
	rows, err := s.db.Timeline(sinceMs, untilMs, project, per)
	if err != nil {
		return uiTimeline{}, err
	}
	choice := strings.TrimSpace(since)
	if choice == "" {
		choice = "7d"
	}
	vm := uiTimeline{
		SinceChoice:  choice,
		Since:        time.UnixMilli(sinceMs).Format("2006-01-02"),
		Until:        time.UnixMilli(untilMs).Format("2006-01-02"),
		Project:      project,
		Per:          per,
		Days:         []uiTimelineDay{},
		SinceChoices: []string{"1d", "7d", "30d", "90d"},
		Total:        len(rows),
	}
	if len(rows) == 0 {
		vm.Note = "这段时间没有笔记/会话/页。换个区间，或先跑 mnemo maintain。"
		return vm, nil
	}
	byDay := map[string]int{}
	for _, r := range rows {
		d := time.UnixMilli(r.At).Format("2006-01-02")
		if byDay[d] == len(vm.Days) { // 第一次见到这一天
			vm.Days = append(vm.Days, uiTimelineDay{Day: d, Rows: []uiTimelineRow{}, Count: map[string]int{}})
			byDay[d] = len(vm.Days) - 1
		}
		idx, ok := byDay[d]
		if !ok {
			continue
		}
		row := uiTimelineRow{
			Kind: r.Kind, ID: r.ID, Title: clipRunes(r.Title, 80),
			Project: projName(r.Project), Meta: r.Meta,
			At:    time.UnixMilli(r.At).Format("15:04"),
			Label: map[string]string{"note": "笔记", "session": "会话", "page": "页"}[r.Kind],
		}
		switch r.Kind {
		case "page":
			row.Href = "/pages/" + r.ID
		case "session":
			row.Href = "/sessions/" + r.ID
			if len(row.ID) > 8 {
				row.ID = row.ID[:8]
			}
		}
		vm.Days[idx].Rows = append(vm.Days[idx].Rows, row)
		vm.Days[idx].Count[r.Kind]++
	}
	return vm, nil
}

// timelinePage GET /timeline：默认最近 7 天。
func (s *uiServer) timelinePage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	per, _ := strconv.Atoi(q.Get("per"))
	vm, err := s.timelineVM(q.Get("since"), q.Get("until"), strings.TrimSpace(q.Get("project")), per)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.render(w, r, "timeline", "时间线", vm)
}

// 让 store.TimelineEntry 的类型在本文件可见（模板/测试都用它的字段）。
var _ = store.TimelineEntry{}
