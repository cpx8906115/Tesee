package mediaserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestClassifySTRMThreeState(t *testing.T) {
	dir := t.TempDir()
	strm := filepath.Join(dir, "示例.strm")
	target := filepath.Join(dir, "示例.mkv")
	if err := os.WriteFile(strm, []byte(target), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, path, source string
		probe              bool
		state, reason      string
		fixable            bool
	}{
		{"alive local", strm, target, false, strmAlive, "local_target_present", false},
		{"empty source", strm, "", false, strmDead, "empty_source", true},
		{"strm gone dir present", filepath.Join(dir, "gone.strm"), target, false,
			strmDead, "strm_file_missing", true},
		{"target gone dir present", strm, filepath.Join(dir, "gone.mkv"), false,
			strmDead, "local_target_missing", true},
		{"cloud mount absent", strm, "/CloudNAS/115open/媒体/电影/x.mkv", false,
			strmUnknown, "target_unreachable", false},
		{"root unavailable", "/nonexistent-root-xyz/x.strm", target, false,
			strmUnknown, "strm_root_unavailable", false},
		{"http unprobed", strm, "https://example.com/x.mkv", false,
			strmUnknown, "http_unprobed", false},
	}
	for _, tc := range cases {
		state, reason, _, fixable := classifySTRM(tc.path, tc.source, tc.probe)
		if state != tc.state || reason != tc.reason || fixable != tc.fixable {
			t.Errorf("%s: got %s/%s fixable=%v want %s/%s fixable=%v",
				tc.name, state, reason, fixable, tc.state, tc.reason, tc.fixable)
		}
	}
	// HTTP probe: 404 dead but NOT fixable; 403 unknown.
	srv404 := httptest.NewServer(http.NotFoundHandler())
	defer srv404.Close()
	state, reason, _, fixable := classifySTRM(strm, srv404.URL+"/x.mkv", true)
	if state != strmDead || reason != "http_dead" || fixable {
		t.Errorf("http 404: %s/%s fixable=%v", state, reason, fixable)
	}
	srv403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv403.Close()
	state, _, _, _ = classifySTRM(strm, srv403.URL+"/x.mkv", true)
	if state != strmUnknown {
		t.Errorf("http 403 must be unknown, got %s", state)
	}
}

func TestQuarantineDest(t *testing.T) {
	got := quarantineDest("/media/strm", "/media/strm/电影/示例/示例.strm")
	want := "/media/strm/.tesee-quarantine/电影/示例/示例.strm.quarantined"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	got = quarantineDest("", "/elsewhere/x.strm")
	if got != "/elsewhere/.tesee-quarantine/x.strm.quarantined" {
		t.Fatalf("fallback %q", got)
	}
}

// DB-backed: audit counts/coverage over a known denominator, fix
// quarantines only the safe subset and never touches the cloud
// target (here: a local file standing in for it stays put).
func TestSTRMAuditRunAndFix(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	root := f.dir
	mk := func(rel, content string) string {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	aliveTarget := mk("alive.mkv", "data")
	aliveStrm := mk("alive.strm", aliveTarget)
	deadStrm := mk("dead.strm", "")
	cloudStrm := mk("cloud.strm", "/CloudNAS/115open/媒体/x.mkv")
	insert := func(name, path, source string) int64 {
		var id int64
		err := f.st.Pool().QueryRow(ctx, `
INSERT INTO items(library_id,root_id,type,name,sort_name,path,source_path,is_strm)
VALUES($1,$2,'movie',$3,$3,$4,$5,true) RETURNING id`,
			f.libID, f.root.ID, name, path, source).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	aliveID := insert("活", aliveStrm, aliveTarget)
	deadID := insert("死", deadStrm, "")
	cloudID := insert("云", cloudStrm, "/CloudNAS/115open/媒体/x.mkv")

	rep, err := f.svc.RunSTRMAudit(ctx, 500, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 3 || rep.Scanned != 3 || rep.CoveragePct != 100 ||
		rep.Alive != 1 || rep.Dead != 1 || rep.Unknown != 1 || rep.Fixable != 1 {
		t.Fatalf("report %+v", rep)
	}
	// Partial slice: coverage is honest about the denominator.
	rep2, err := f.svc.RunSTRMAudit(ctx, 1, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Total != 3 || rep2.Scanned != 1 || rep2.CoveragePct > 34 {
		t.Fatalf("partial report %+v", rep2)
	}

	// Fix all three: only the dead-empty one quarantines.
	results, err := f.svc.FixSTRMAudit(ctx, []strmFixRequest{
		{ItemID: aliveID, Path: aliveStrm, SourcePath: aliveTarget},
		{ItemID: deadID, Path: deadStrm, SourcePath: ""},
		{ItemID: cloudID, Path: cloudStrm, SourcePath: "/CloudNAS/115open/媒体/x.mkv"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if results[0].OK || !results[1].OK || results[2].OK {
		t.Fatalf("fix results %+v", results)
	}
	if _, err := os.Stat(deadStrm); !os.IsNotExist(err) {
		t.Fatalf("dead strm still in place: %v", err)
	}
	if _, err := os.Stat(results[1].QuarantinePath); err != nil {
		t.Fatalf("quarantined file missing: %v", err)
	}
	if _, err := os.Stat(aliveTarget); err != nil {
		t.Fatalf("target touched: %v", err)
	}
	if _, err := os.Stat(cloudStrm); err != nil {
		t.Fatalf("unknown cloud strm touched: %v", err)
	}
	// Stale snapshot refuses.
	results, err = f.svc.FixSTRMAudit(ctx, []strmFixRequest{
		{ItemID: cloudID, Path: "/stale/path.strm", SourcePath: "/CloudNAS/115open/媒体/x.mkv"},
	})
	if err != nil || results[0].OK {
		t.Fatalf("stale fix %+v err %v", results, err)
	}
	// Acceptance on the alive local item: alive, ≤1KB, no play record.
	res, err := f.svc.PlaybackAcceptance(ctx, aliveID, "TestUA")
	if err != nil {
		t.Fatal(err)
	}
	if res.State != "alive" || res.BytesRead == 0 || res.BytesRead > 1024 {
		t.Fatalf("acceptance %+v", res)
	}
	var plays int
	if err := f.st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM play_records WHERE item_id=$1`, aliveID).Scan(&plays); err != nil {
		t.Fatal(err)
	}
	if plays != 0 {
		t.Fatalf("acceptance wrote %d play records", plays)
	}
}
