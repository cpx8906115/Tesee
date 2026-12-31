package web

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func strp(s string) *string { return &s }
func boolp(b bool) *bool    { return &b }
func intp(n int) *int       { return &n }
func i64p(n int64) *int64   { return &n }

func TestArchiveTaskCreateDefaults(t *testing.T) {
	task, err := mergeArchiveTaskInput(archiveTaskRow{}, archiveTaskInput{
		Name: strp("115归档"), Drive: strp("p115"),
		WatchDir: strp("/最近接收"), TargetRoot: strp("/sylink"),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if task.Enabled || !task.DryRun {
		t.Fatalf("create defaults must be disabled+dry_run: %+v", task)
	}
	if task.IntervalMinutes != 5 || !task.UseAI || !task.DeleteEmptyDir {
		t.Fatalf("create defaults: %+v", task)
	}
	// Explicit opt-in is honoured.
	task, err = mergeArchiveTaskInput(archiveTaskRow{}, archiveTaskInput{
		Drive: strp("guangya"), WatchDir: strp("/a"), TargetRoot: strp("/b"),
		Enabled: boolp(true), DryRun: boolp(false),
	}, true)
	if err != nil || !task.Enabled || task.DryRun {
		t.Fatalf("explicit enabled/dry_run: %+v err=%v", task, err)
	}
}

func TestArchiveTaskValidation(t *testing.T) {
	valid := archiveTaskInput{
		Drive: strp("local"), WatchDir: strp("/w"), TargetRoot: strp("/t"),
	}
	cases := []struct {
		name string
		mut  func(*archiveTaskInput)
	}{
		{"bad drive", func(in *archiveTaskInput) { in.Drive = strp("aliyun") }},
		{"empty watch", func(in *archiveTaskInput) { in.WatchDir = strp(" ") }},
		{"empty target", func(in *archiveTaskInput) { in.TargetRoot = strp("") }},
		{"interval 0", func(in *archiveTaskInput) { in.IntervalMinutes = intp(0) }},
		{"fixed type without id", func(in *archiveTaskInput) { in.FixedMediaType = strp("tv") }},
		{"fixed id without type", func(in *archiveTaskInput) { in.FixedTMDBID = i64p(42) }},
		{"fixed bad type", func(in *archiveTaskInput) {
			in.FixedTMDBID = i64p(42)
			in.FixedMediaType = strp("series")
		}},
		{"movie with season", func(in *archiveTaskInput) {
			in.FixedTMDBID = i64p(42)
			in.FixedMediaType = strp("movie")
			in.FixedSeason = intp(1)
		}},
		{"negative season", func(in *archiveTaskInput) {
			in.FixedTMDBID = i64p(42)
			in.FixedMediaType = strp("tv")
			in.FixedSeason = intp(-1)
		}},
		{"rules not array", func(in *archiveTaskInput) {
			in.CategoryRules = json.RawMessage(`{"subdir":"电影"}`)
		}},
		{"rule without subdir", func(in *archiveTaskInput) {
			in.CategoryRules = json.RawMessage(`[{"media_type":"tv"}]`)
		}},
		{"rule bad media_type", func(in *archiveTaskInput) {
			in.CategoryRules = json.RawMessage(`[{"media_type":"series","subdir":"剧"}]`)
		}},
	}
	for _, c := range cases {
		in := valid
		c.mut(&in)
		if _, err := mergeArchiveTaskInput(archiveTaskRow{}, in, true); err == nil {
			t.Errorf("%s: expected validation error", c.name)
		}
	}
	// Fixed TV mapping with season is valid.
	in := valid
	in.FixedTMDBID, in.FixedMediaType, in.FixedSeason = i64p(297924), strp("tv"), intp(1)
	in.SkipExisting = boolp(true)
	if _, err := mergeArchiveTaskInput(archiveTaskRow{}, in, true); err != nil {
		t.Fatalf("fixed tv: %v", err)
	}
}

func TestArchiveTaskUpdateMergeKeepsOmitted(t *testing.T) {
	base := archiveTaskRow{
		ID: 7, Name: "旧", Drive: "p115", WatchDir: "/w", TargetRoot: "/t",
		Enabled: true, DryRun: false, IntervalMinutes: 15,
		CategoryRules: json.RawMessage(`[]`),
	}
	task, err := mergeArchiveTaskInput(base, archiveTaskInput{
		Name: strp("新"),
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if task.Name != "新" || !task.Enabled || task.DryRun ||
		task.IntervalMinutes != 15 || task.WatchDir != "/w" {
		t.Fatalf("merge must keep omitted fields: %+v", task)
	}
	// Clearing a fixed mapping requires clearing all three.
	base.FixedTMDBID, base.FixedMediaType, base.FixedSeason = 42, "tv", 1
	if _, err := mergeArchiveTaskInput(base, archiveTaskInput{
		FixedTMDBID: i64p(0),
	}, false); err == nil {
		t.Fatal("partial fixed clear must be rejected")
	}
	task, err = mergeArchiveTaskInput(base, archiveTaskInput{
		FixedTMDBID: i64p(0), FixedMediaType: strp(""), FixedSeason: intp(0),
	}, false)
	if err != nil || task.FixedTMDBID != 0 {
		t.Fatalf("full fixed clear: %+v err=%v", task, err)
	}
}

// 防误改 diff (2026-12-20 A组7): dangerous fields flagged,
// safe-direction toggles not, create only dangerous when going
// live, category_rules whitespace/key-order is not a change.
func TestArchiveTaskDiffDangerous(t *testing.T) {
	base := archiveTaskRow{
		ID: 7, Name: "旧", Drive: "p115", WatchDir: "/w", TargetRoot: "/t",
		Enabled: false, DryRun: true, IntervalMinutes: 5,
		CategoryRules: json.RawMessage(`[{"media_type":"tv","subdir":"剧"}]`),
	}
	next := base
	next.Name = "新"
	next.WatchDir = "/w2"
	next.IntervalMinutes = 1
	next.Enabled = true
	next.DryRun = false
	next.CategoryRules = json.RawMessage(`[ { "subdir" : "剧", "media_type" : "tv" } ]`)
	changes := diffArchiveTask(base, next, false)
	byField := map[string]archiveTaskChange{}
	for _, c := range changes {
		byField[c.Field] = c
	}
	if _, ok := byField["category_rules"]; ok {
		t.Errorf("rules reformat must not diff: %+v", changes)
	}
	for _, f := range []string{"watch_dir", "interval_minutes", "enabled", "dry_run"} {
		if !byField[f].Dangerous || byField[f].Impact == "" {
			t.Errorf("%s must be dangerous with impact: %+v", f, byField[f])
		}
	}
	if byField["name"].Dangerous {
		t.Errorf("rename must be safe: %+v", byField["name"])
	}
	if byField["watch_dir"].Old != "/w" || byField["watch_dir"].New != "/w2" {
		t.Errorf("watch_dir old/new: %+v", byField["watch_dir"])
	}
	if !archiveTaskNeedsConfirm(changes) {
		t.Fatal("dangerous diff must need confirm")
	}
	// Safe direction: disabling + back to dry-run needs no confirm.
	live := base
	live.Enabled, live.DryRun = true, false
	if archiveTaskNeedsConfirm(diffArchiveTask(live, base, false)) {
		t.Fatal("disable/dry-run must not need confirm")
	}
	// Create: dirs/drive are preview-only; going live is dangerous.
	created := archiveTaskCreateBase()
	created.Drive, created.WatchDir, created.TargetRoot = "guangya", "/a", "/b"
	if archiveTaskNeedsConfirm(diffArchiveTask(
		archiveTaskCreateBase(), created, true)) {
		t.Fatal("disabled+dry-run create must not need confirm")
	}
	created.Enabled, created.DryRun = true, false
	if !archiveTaskNeedsConfirm(diffArchiveTask(
		archiveTaskCreateBase(), created, true)) {
		t.Fatal("live create must need confirm")
	}
	// No-op diff is empty.
	if got := diffArchiveTask(base, base, false); len(got) != 0 {
		t.Fatalf("no-op diff: %+v", got)
	}
}

// The confirm gate itself: dangerous + no confirm = 409 with
// the diff; confirm:true (or a safe diff) passes.
func TestArchiveTaskConfirmGate(t *testing.T) {
	base := archiveTaskRow{WatchDir: "/w", TargetRoot: "/t", Drive: "p115",
		IntervalMinutes: 5, CategoryRules: json.RawMessage(`[]`)}
	next := base
	next.TargetRoot = "/elsewhere"
	changes := diffArchiveTask(base, next, false)

	rec := httptest.NewRecorder()
	if confirmArchiveTaskSave(rec, archiveTaskInput{}, changes) {
		t.Fatal("unconfirmed dangerous save must be refused")
	}
	if rec.Code != 409 {
		t.Fatalf("gate status = %d, want 409", rec.Code)
	}
	var body struct {
		Code    string              `json:"code"`
		Changes []archiveTaskChange `json:"changes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil ||
		body.Code != "confirm_required" || len(body.Changes) != 1 ||
		body.Changes[0].Field != "target_root" {
		t.Fatalf("gate body: %s err=%v", rec.Body.String(), err)
	}
	rec = httptest.NewRecorder()
	if !confirmArchiveTaskSave(rec,
		archiveTaskInput{Confirm: boolp(true)}, changes) {
		t.Fatal("confirmed dangerous save must pass")
	}
	rec = httptest.NewRecorder()
	safe := diffArchiveTask(base, func() archiveTaskRow {
		n := base
		n.Name = "改名"
		return n
	}(), false)
	if !confirmArchiveTaskSave(rec, archiveTaskInput{}, safe) {
		t.Fatal("safe save must pass without confirm")
	}
}

// v55 naming_templates: stored normalized (defaults dropped),
// validated on save, diffed as a dangerous change, omitted on
// update keeps the stored value, explicit null clears.
func TestArchiveTaskNamingTemplates(t *testing.T) {
	base := archiveTaskInput{
		Drive: strp("local"), WatchDir: strp("/w"), TargetRoot: strp("/t"),
	}
	// All-default form values normalize to {} (no phantom diff).
	in := base
	in.NamingTemplates = json.RawMessage(
		`{"folder":"{title}{?year: ({year})} {tmdb_tag}","season":"Season {season}"}`)
	task, err := mergeArchiveTaskInput(archiveTaskRow{}, in, true)
	if err != nil {
		t.Fatal(err)
	}
	if string(task.NamingTemplates) != "{}" {
		t.Fatalf("defaults must normalize to {}: %s", task.NamingTemplates)
	}
	if ch := diffArchiveTask(archiveTaskCreateBase(), task, true); len(ch) != 0 {
		// drive/watch/target differ from create base; naming must not.
		for _, c := range ch {
			if c.Field == "naming_templates" {
				t.Fatalf("phantom naming diff: %+v", ch)
			}
		}
	}
	// Custom component stored, defaults dropped.
	in.NamingTemplates = json.RawMessage(
		`{"season":"S{season2}","tv_file":"{title}.{season_episode}{ext}"}`)
	task, err = mergeArchiveTaskInput(archiveTaskRow{}, in, true)
	if err != nil {
		t.Fatal(err)
	}
	if string(task.NamingTemplates) != `{"season":"S{season2}"}` {
		t.Fatalf("normalized store: %s", task.NamingTemplates)
	}
	// Invalid template / unknown key / non-string rejected.
	for _, raw := range []string{
		`{"folder":"{title} {bogus} {tmdb_tag}"}`,
		`{"bogus":"x"}`,
		`{"season":3}`,
		`["season"]`,
	} {
		in.NamingTemplates = json.RawMessage(raw)
		if _, err := mergeArchiveTaskInput(archiveTaskRow{}, in, true); err == nil {
			t.Errorf("%s: expected validation error", raw)
		}
	}
	// Update: omitted keeps, diff is dangerous, null clears.
	stored := task
	stored.ID = 9
	kept, err := mergeArchiveTaskInput(stored,
		archiveTaskInput{Name: strp("改名")}, false)
	if err != nil || string(kept.NamingTemplates) != `{"season":"S{season2}"}` {
		t.Fatalf("omitted must keep: %s err=%v", kept.NamingTemplates, err)
	}
	cleared, err := mergeArchiveTaskInput(stored, archiveTaskInput{
		NamingTemplates: json.RawMessage("null")}, false)
	if err != nil || string(cleared.NamingTemplates) != "{}" {
		t.Fatalf("null must clear: %s err=%v", cleared.NamingTemplates, err)
	}
	changes := diffArchiveTask(stored, cleared, false)
	if len(changes) != 1 || changes[0].Field != "naming_templates" ||
		!changes[0].Dangerous || changes[0].Impact == "" {
		t.Fatalf("naming diff must be one dangerous change: %+v", changes)
	}
	if !archiveTaskNeedsConfirm(changes) {
		t.Fatal("naming change must need confirm")
	}
}
