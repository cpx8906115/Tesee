package archive

import (
	"context"
	"testing"
	"time"
)

// Subtitle-only mode filtering every video must be counted, not
// silent (2026-12-27: archive_subtitle_only left on, E27/E28 sat
// in 最近接收 for 4.5h while every poll reported success).
func TestPollMonitorCountsFiltered(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	obs := []FileObs{
		{Path: "/watch/ep27.mkv", Size: 100, Mtime: now},
		{Path: "/watch/ep28.mkv", Size: 100, Mtime: now},
	}
	mon := &PollMonitor{
		Sources: []WatchSource{pollSource(obs, func(FileObs) Result {
			t.Fatal("video must not archive in subtitle-only mode")
			return Result{}
		})},
		States: NewMemoryStateStore(),
	}
	mon.Enabled = enabled()
	mon.Accept = IsSubtitle
	sum, err := mon.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sum.Filtered != 2 || sum.Checked != 0 || sum.Archived != 0 {
		t.Fatalf("sum=%+v, want filtered=2 checked=0 archived=0", sum)
	}
}
