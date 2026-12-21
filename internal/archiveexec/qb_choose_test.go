package archiveexec

import "testing"

// qB archive must only ever choose a 115 task (先上云再归档):
// prefix/fallback selection of a 光鸭/local task previously
// local-archived and reported success.
func TestChooseTaskOnly115(t *testing.T) {
	cfg := testConfig(nil, showTMDB())
	gy := Task{ID: 1, Name: "光鸭", Enabled: true, WatchDir: "/CloudNAS/光鸭云盘/来自：分享"}
	local := Task{ID: 2, Name: "本地", Enabled: true, WatchDir: "/downloads"}
	if got := chooseTask([]Task{gy, local}, cfg, "/downloads/x", "/downloads/x/a.mkv"); got != nil {
		t.Fatalf("non-115 tasks chosen: %+v", got)
	}
	p115 := Task{ID: 3, Name: "115", Enabled: true, WatchDir: "/CloudNAS/115open/sylink"}
	got := chooseTask([]Task{gy, p115}, cfg, "", "/downloads/a.mkv")
	if got == nil || got.ID != 3 {
		t.Fatalf("115 task not chosen: %+v", got)
	}
	p115.Enabled = false
	if got := chooseTask([]Task{p115}, cfg, "", "/downloads/a.mkv"); got != nil {
		t.Fatalf("disabled 115 chosen: %+v", got)
	}
}
