package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// Archive task CRUD routes are registered admin-only and round-trip
// through the real DB; run on a disabled task is a 409, not a
// fake queue. Unauthenticated access is refused.
func TestArchiveTasksCRUDAPI(t *testing.T) {
	srv, client, _, st := newWebServerStore(t)

	// Unauthenticated: no cookie jar.
	resp, err := http.Get(srv.URL + "/api/archive/tasks")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == 200 {
		t.Fatal("unauthenticated list must not succeed")
	}

	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		var rdr *strings.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		} else {
			rdr = strings.NewReader("")
		}
		req, err := http.NewRequest(method, srv.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	code, created := do("POST", "/api/archive/tasks",
		`{"name":"测试","drive":"p115","watch_dir":"/最近接收","target_root":"/sylink"}`)
	if code != 201 {
		t.Fatalf("create: %d %v", code, created)
	}
	if created["enabled"] != false || created["dry_run"] != true {
		t.Fatalf("create defaults: %v", created)
	}
	id := int64(created["id"].(float64))
	path := "/api/archive/tasks/" + strconv.FormatInt(id, 10)

	if code, out := do("POST", "/api/archive/tasks",
		`{"drive":"aliyun","watch_dir":"/w","target_root":"/t"}`); code != 400 {
		t.Fatalf("bad drive: %d %v", code, out)
	}
	if code, out := do("PUT", path, `{"name":"改名"}`); code != 200 ||
		out["name"] != "改名" || out["watch_dir"] != "/最近接收" {
		t.Fatalf("update merge: %d %v", code, out)
	}
	if code, out := do("POST", path+"/run", ""); code != 409 {
		t.Fatalf("run disabled: %d %v, want 409", code, out)
	}
	// 防误改 (A组7): a dangerous edit without confirm is a 409
	// carrying the diff, and the stored value does not move;
	// with confirm:true it saves. A live create likewise.
	if code, out := do("PUT", path, `{"target_root":"/别处"}`); code != 409 ||
		out["code"] != "confirm_required" {
		t.Fatalf("dangerous unconfirmed: %d %v, want 409 confirm_required", code, out)
	} else if changes, _ := out["changes"].([]any); len(changes) != 1 {
		t.Fatalf("confirm diff: %v", out["changes"])
	}
	if code, out := do("PUT", path,
		`{"target_root":"/别处","confirm":true}`); code != 200 ||
		out["target_root"] != "/别处" {
		t.Fatalf("dangerous confirmed: %d %v", code, out)
	}
	if code, out := do("POST", "/api/archive/tasks",
		`{"drive":"local","watch_dir":"/w","target_root":"/t","enabled":true,"dry_run":false}`); code != 409 ||
		out["code"] != "confirm_required" {
		t.Fatalf("live create unconfirmed: %d %v", code, out)
	}
	// v55 naming_templates: create-default is {}, a template
	// change is dangerous (409 without confirm, stored value
	// unmoved), confirmed save persists normalized, invalid
	// template is a 400, omitted PUT keeps it.
	if nt, _ := created["naming_templates"].(map[string]any); len(nt) != 0 {
		t.Fatalf("create naming_templates: %v", created["naming_templates"])
	}
	if code, out := do("PUT", path,
		`{"naming_templates":{"season":"S{season2}"}}`); code != 409 ||
		out["code"] != "confirm_required" {
		t.Fatalf("naming unconfirmed: %d %v, want 409", code, out)
	}
	if code, out := do("PUT", path,
		`{"naming_templates":{"season":"S{season2}","folder":"{title}{?year: ({year})} {tmdb_tag}"},"confirm":true}`); code != 200 {
		t.Fatalf("naming confirmed: %d %v", code, out)
	} else if nt, _ := out["naming_templates"].(map[string]any); len(nt) != 1 ||
		nt["season"] != "S{season2}" {
		t.Fatalf("naming normalized store: %v", out["naming_templates"])
	}
	if code, out := do("PUT", path, `{"name":"再改名"}`); code != 200 {
		t.Fatalf("rename keep naming: %d %v", code, out)
	} else if nt, _ := out["naming_templates"].(map[string]any); nt["season"] != "S{season2}" {
		t.Fatalf("omitted PUT must keep naming: %v", out["naming_templates"])
	}
	if code, out := do("PUT", path,
		`{"naming_templates":{"folder":"{bogus}"},"confirm":true}`); code != 400 {
		t.Fatalf("invalid naming: %d %v, want 400", code, out)
	}
	if code, _ := do("DELETE", path, ""); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := do("DELETE", path, ""); code != 404 {
		t.Fatalf("delete missing: %d, want 404", code)
	}
	if code, _ := do("PUT", "/api/archive/tasks/999999", `{"name":"x"}`); code != 404 {
		t.Fatalf("update missing: %d, want 404", code)
	}

	// Change record: create/update/delete all landed in
	// audit_log in the same transaction, update detail carries
	// the field old→new (target_root /sylink → /别处）.
	rows, err := st.Pool().Query(context.Background(), `
SELECT action, detail::text FROM audit_log
WHERE target_kind='archive_task' AND target_id=$1 ORDER BY id`,
		strconv.FormatInt(id, 10))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var actions []string
	sawTargetDiff := false
	sawNamingDiff := false
	for rows.Next() {
		var action, detail string
		if err := rows.Scan(&action, &detail); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, action)
		if action == "archive_task_update" &&
			strings.Contains(detail, `"field": "target_root"`) &&
			strings.Contains(detail, "/别处") {
			sawTargetDiff = true
		}
		if action == "archive_task_update" &&
			strings.Contains(detail, `"field": "naming_templates"`) &&
			strings.Contains(detail, "S{season2}") {
			sawNamingDiff = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := "archive_task_create,archive_task_update,archive_task_update,archive_task_update,archive_task_update,archive_task_delete"
	if strings.Join(actions, ",") != want || !sawTargetDiff || !sawNamingDiff {
		t.Fatalf("audit actions=%v sawTargetDiff=%v sawNamingDiff=%v, want %s + diffs",
			actions, sawTargetDiff, sawNamingDiff, want)
	}
}
