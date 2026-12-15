package archive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeCloud struct {
	files     map[string]int64 // targetPath -> size
	uploads   int
	lookups   int
	uploadErr error
	landSize  int64 // size recorded on upload; -1 = never lands
}

func (f *fakeCloud) Upload(_ context.Context, _, target string, size int64) error {
	f.uploads++
	if f.uploadErr != nil {
		return f.uploadErr
	}
	if f.landSize >= 0 {
		s := f.landSize
		if s == 0 {
			s = size
		}
		f.files[target] = s
	}
	return nil
}

func (f *fakeCloud) Lookup(_ context.Context, target string) (RemoteFile, bool, error) {
	f.lookups++
	size, ok := f.files[target]
	return RemoteFile{Name: filepath.Base(target), Size: size}, ok, nil
}

type fakeStrm struct {
	writes map[string]string
	err    error
}

func (f *fakeStrm) WriteStrm(_ context.Context, path, content string) error {
	if f.err != nil {
		return f.err
	}
	if f.writes == nil {
		f.writes = map[string]string{}
	}
	f.writes[path] = content
	return nil
}

type fakeFallback struct {
	archives int
	deletes  []string
	path     string
}

func (f *fakeFallback) ArchiveLocal(_ context.Context, _ Task, plan Plan, _ string) (FallbackResult, error) {
	f.archives++
	f.path = "/local" + plan.TargetPath
	return FallbackResult{Path: f.path, Existed: f.archives > 1}, nil
}

func (f *fakeFallback) DeleteLocal(_ context.Context, path string) error {
	f.deletes = append(f.deletes, path)
	return nil
}

func cloudReq() CloudRequest {
	return CloudRequest{
		Task:        Task{TargetRoot: "/cloud", StrmRoot: "/strm"},
		SourcePath:  "/downloads/ep.mkv",
		Size:        100,
		Recognition: tvRec(),
	}
}

func newCloudFirst(cloud *fakeCloud, strm *fakeStrm, fb *fakeFallback, retries RetryStore, now *time.Time) CloudFirst {
	return CloudFirst{
		Enabled: true, Uploader: cloud, Verifier: cloud, Strm: strm,
		Fallback: fb, Retries: retries,
		VerifyDelay: time.Millisecond,
		Now:         func() time.Time { return *now },
		Sleep:       func(context.Context, time.Duration) error { return nil },
	}
}

func TestCloudDryRunZeroWrite(t *testing.T) {
	cloud := &fakeCloud{files: map[string]int64{}}
	strm := &fakeStrm{}
	fb := &fakeFallback{}
	retries := NewMemoryRetryStore()
	now := time.Unix(10000, 0)
	cf := newCloudFirst(cloud, strm, fb, retries, &now)
	cf.Enabled = false // default-off write path
	res := cf.Archive(context.Background(), cloudReq())
	if res.Status != StatusDryRun || res.Plan.Status != StatusPlanned || res.TargetPath == "" {
		t.Fatalf("res=%+v", res)
	}
	if cloud.uploads != 0 || cloud.lookups != 0 || len(strm.writes) != 0 || fb.archives != 0 {
		t.Errorf("dry-run wrote: uploads=%d lookups=%d strm=%v fb=%d",
			cloud.uploads, cloud.lookups, strm.writes, fb.archives)
	}
	// Per-task dry_run also rehearses even when enabled.
	cf.Enabled = true
	req := cloudReq()
	req.Task.DryRun = true
	if res := cf.Archive(context.Background(), req); res.Status != StatusDryRun {
		t.Fatalf("task dry res=%+v", res)
	}
	if cloud.uploads != 0 || len(strm.writes) != 0 {
		t.Error("task dry-run wrote")
	}
}

func TestCloudSuccessAndAlreadyUploaded(t *testing.T) {
	cloud := &fakeCloud{files: map[string]int64{}}
	strm := &fakeStrm{}
	fb := &fakeFallback{}
	now := time.Unix(10000, 0)
	cf := newCloudFirst(cloud, strm, fb, NewMemoryRetryStore(), &now)
	res := cf.Archive(context.Background(), cloudReq())
	if res.Status != StatusSuccess || cloud.uploads != 1 || fb.archives != 0 {
		t.Fatalf("res=%+v uploads=%d fb=%d", res, cloud.uploads, fb.archives)
	}
	// STRM content is exactly the cloud logical target path.
	if got := strm.writes[res.StrmPath]; got != res.TargetPath {
		t.Errorf("strm content=%q want %q", got, res.TargetPath)
	}
	// Re-run: same name+size already in cloud → no re-upload, success.
	res = cf.Archive(context.Background(), cloudReq())
	if res.Status != StatusSuccess || !res.AlreadyInCloud || cloud.uploads != 1 {
		t.Fatalf("rerun res=%+v uploads=%d", res, cloud.uploads)
	}
}

func TestCloudConflictDifferentSize(t *testing.T) {
	req := cloudReq()
	plan := PlanTarget(req.Task, "ep.mkv", req.Recognition)
	cloud := &fakeCloud{files: map[string]int64{plan.TargetPath: 999}}
	strm := &fakeStrm{}
	fb := &fakeFallback{}
	now := time.Unix(10000, 0)
	cf := newCloudFirst(cloud, strm, fb, NewMemoryRetryStore(), &now)
	res := cf.Archive(context.Background(), req)
	if res.Status != StatusSkippedConflict {
		t.Fatalf("res=%+v", res)
	}
	if cloud.uploads != 0 || len(strm.writes) != 0 || fb.archives != 0 {
		t.Error("conflict must not upload/write/fallback")
	}
}

func TestCloudFailureFallbackThrottleAndRetryDeletesFallback(t *testing.T) {
	ctx := context.Background()
	cloud := &fakeCloud{files: map[string]int64{}, uploadErr: errors.New("boom")}
	strm := &fakeStrm{}
	fb := &fakeFallback{}
	retries := NewMemoryRetryStore()
	now := time.Unix(10000, 0)
	cf := newCloudFirst(cloud, strm, fb, retries, &now)

	// Failure: local fallback retained, failed status, retry recorded.
	res := cf.Archive(ctx, cloudReq())
	if res.Status != StatusFailed || fb.archives != 1 || res.FallbackPath == "" {
		t.Fatalf("fail res=%+v fb=%d", res, fb.archives)
	}
	if !strings.Contains(res.Error, "待重试") {
		t.Errorf("error=%q", res.Error)
	}
	if len(strm.writes) != 0 {
		t.Error("STRM written despite cloud failure")
	}
	// Within 1h: throttled, zero new attempts/writes.
	now = now.Add(30 * time.Minute)
	res = cf.Archive(ctx, cloudReq())
	if res.Status != StatusThrottled || cloud.uploads != 1 || fb.archives != 1 {
		t.Fatalf("throttled res=%+v uploads=%d fb=%d", res, cloud.uploads, fb.archives)
	}
	// After 1h, upload now works: success, fallback copy deleted,
	// retry record cleared, STRM written.
	now = now.Add(31 * time.Minute)
	cloud.uploadErr = nil
	res = cf.Archive(ctx, cloudReq())
	if res.Status != StatusSuccess || cloud.uploads != 2 {
		t.Fatalf("retry res=%+v uploads=%d", res, cloud.uploads)
	}
	if len(fb.deletes) != 1 || fb.deletes[0] != fb.path {
		t.Errorf("fallback deletes=%v want [%s]", fb.deletes, fb.path)
	}
	if _, found, _ := retries.GetRetry(ctx, cloudReq().SourcePath+"|"+res.TargetPath); found {
		t.Error("retry record not cleared")
	}
	if strm.writes[res.StrmPath] != res.TargetPath {
		t.Errorf("strm=%v", strm.writes)
	}
	// Force bypasses throttle.
	cloud2 := &fakeCloud{files: map[string]int64{}, uploadErr: errors.New("x")}
	fb2 := &fakeFallback{}
	cf2 := newCloudFirst(cloud2, &fakeStrm{}, fb2, NewMemoryRetryStore(), &now)
	cf2.Archive(ctx, cloudReq())
	req := cloudReq()
	req.Force = true
	if res := cf2.Archive(ctx, req); res.Status != StatusFailed || cloud2.uploads != 2 {
		t.Fatalf("force res=%+v uploads=%d", res, cloud2.uploads)
	}
}

func TestCloudVerifyLandingFailureFallsBack(t *testing.T) {
	// Upload "succeeds" but file never lands → verify exhausts → fallback.
	cloud := &fakeCloud{files: map[string]int64{}, landSize: -1}
	fb := &fakeFallback{}
	now := time.Unix(10000, 0)
	cf := newCloudFirst(cloud, &fakeStrm{}, fb, NewMemoryRetryStore(), &now)
	res := cf.Archive(context.Background(), cloudReq())
	if res.Status != StatusFailed || fb.archives != 1 {
		t.Fatalf("res=%+v fb=%d", res, fb.archives)
	}
	if !strings.Contains(res.Error, "未在云端目标目录核实") {
		t.Errorf("error=%q", res.Error)
	}
	// 1 pre-check + 3 verify lookups.
	if cloud.lookups != 4 {
		t.Errorf("lookups=%d want 4", cloud.lookups)
	}
}

func TestFileLocalFallbackKeepsSource(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "dl", "ep.mkv")
	os.MkdirAll(filepath.Dir(src), 0o755)
	os.WriteFile(src, []byte("video"), 0o644)
	task := Task{TargetRoot: filepath.Join(root, "target"), StrmRoot: filepath.Join(root, "strm")}
	plan := PlanTarget(task, "ep.mkv", tvRec())
	fb := FileLocalFallback{}
	out, err := fb.ArchiveLocal(ctx, task, plan, src)
	if err != nil || out.Existed {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Error("source must be kept for seeding")
	}
	if b, _ := os.ReadFile(out.Path); string(b) != "video" {
		t.Errorf("fallback content=%q", b)
	}
	// Second round: same-size copy reported Existed, not overwritten.
	out, err = fb.ArchiveLocal(ctx, task, plan, src)
	if err != nil || !out.Existed {
		t.Fatalf("second out=%+v err=%v", out, err)
	}
	if err := fb.DeleteLocal(ctx, out.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(out.Path); !os.IsNotExist(err) {
		t.Error("fallback not deleted")
	}
	if _, err := os.Stat(src); err != nil {
		t.Error("source deleted with fallback")
	}
}
