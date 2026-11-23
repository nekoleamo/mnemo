package main

import (
	"testing"
	"time"
)

func TestTimelineRangeParsing(t *testing.T) {
	now := parseTestNow(t)
	cases := []struct {
		since, until string
		wantDays     int // since 距 now 的天数
		err          bool
	}{
		{"7d", "", 7, false},
		{"30d", "", 30, false},
		{"", "", 7, false}, // 默认一周
		{"0d", "", 0, true},
		{"7天", "", 0, true},
		{"2026-11-20", "2026-11-24", 0, false},
		{"2026-11-24", "2026-11-20", 0, true}, // 倒序
	}
	for _, c := range cases {
		since, until, err := timelineRange(c.since, c.until, now)
		if c.err {
			if err == nil {
				t.Fatalf("--since %q / --until %q 应报错", c.since, c.until)
			}
			continue
		}
		if err != nil {
			t.Fatalf("--since %q: %v", c.since, err)
		}
		if until < since {
			t.Fatalf("区间反了：%d > %d", since, until)
		}
		if c.wantDays > 0 {
			got := int((now.UnixMilli() - since) / (24 * 3600 * 1000))
			if got != c.wantDays {
				t.Fatalf("--since %q 应是 %d 天前，实际 %d", c.since, c.wantDays, got)
			}
		}
	}
}

// parseTestNow 固定"现在"，避免跨零点抖动。
func parseTestNow(t *testing.T) time.Time {
	t.Helper()
	return time.Date(2026, 11, 27, 12, 0, 0, 0, time.Local)
}
