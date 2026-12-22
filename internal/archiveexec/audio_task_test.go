package archiveexec

import (
	"testing"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/archive"
)

func TestIsAudioTask(t *testing.T) {
	music := Task{Name: "music", Drive: DriveP115,
		WatchDir: "/CloudNAS/115open/音乐", TargetRoot: "/CloudNAS/115open/music",
		StrmRoot: "/media/music"}
	if !isAudioTask(music) {
		t.Fatal("music task not detected as audio task")
	}
	video := Task{Name: "115open", Drive: DriveP115,
		WatchDir: "/CloudNAS/115open/sylink", TargetRoot: "/CloudNAS/115open/媒体",
		StrmRoot: "/media/115open"}
	if isAudioTask(video) {
		t.Fatal("video task detected as audio task")
	}
}

func TestAudioPlanPreservesStructure(t *testing.T) {
	s := &taskSource{task: Task{
		WatchDir: "/CloudNAS/115open/音乐", TargetRoot: "/CloudNAS/115open/music",
		StrmRoot: "/media/music"}}
	plan := s.audioPlan("/CloudNAS/115open/音乐/周杰伦/叶惠美/01 以父之名.flac")
	if plan.Status != archive.StatusPlanned {
		t.Fatalf("status = %s err=%s", plan.Status, plan.Error)
	}
	if plan.TargetPath != "/CloudNAS/115open/音乐/周杰伦/叶惠美/01 以父之名.flac" {
		t.Fatalf("target = %s", plan.TargetPath)
	}
	if plan.StrmPath != "/media/music/周杰伦/叶惠美/01 以父之名.strm" {
		t.Fatalf("strm = %s", plan.StrmPath)
	}
	if p := s.audioPlan("/elsewhere/x.mp3"); p.Status == archive.StatusPlanned {
		t.Fatal("outside-watch audio planned")
	}
}

func TestListingFingerprint(t *testing.T) {
	a := []drives.Entry{{ID: "1", Name: "a.mp3", Size: 10, Modified: 5}, {ID: "2", Name: "sub", IsDir: true, Modified: 6}}
	b := []drives.Entry{a[1], a[0]}
	if listingFingerprint(a) != listingFingerprint(b) {
		t.Fatal("fingerprint must be order-independent")
	}
	c := append([]drives.Entry{}, a...)
	c[0].Size = 11
	if listingFingerprint(a) == listingFingerprint(c) {
		t.Fatal("fingerprint must change when an entry changes")
	}
	d := append(append([]drives.Entry{}, a...), drives.Entry{ID: "3", Name: "new.mp3"})
	if listingFingerprint(a) == listingFingerprint(d) {
		t.Fatal("fingerprint must change when an entry is added")
	}
}
