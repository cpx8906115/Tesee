package web

import (
	"strings"
	"testing"
)

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func TestMergeLogRows(t *testing.T) {
	rows := []recordRow{
		{ID: 3, Kind: "job", Title: "qb-archive", Status: "failed", Detail: "qB 网络失败"},
		{ID: 2, Kind: "job", Title: "qb-archive", Status: "failed", Detail: "qB 网络失败"},
		{ID: 1, Kind: "scan", Title: "库 1", Status: "done", Detail: "发现 10"},
	}
	out := mergeLogRows(rows, 100)
	if len(out) != 2 || out[0].ID != 3 || out[0].Detail != "qB 网络失败 （×2）" {
		t.Fatalf("merge = %+v", out)
	}
	if got := mergeLogRows(rows, 1); len(got) != 1 {
		t.Fatalf("limit = %d", len(got))
	}
}

func TestLogTypeLevelFilters(t *testing.T) {
	if logTypeOf("bogus") != "global" || logTypeOf("subs") != "subs" {
		t.Fatal("log type whitelist")
	}
	if logLevelOf("error") != "ERROR" || logLevelOf("bogus") != "ALL" {
		t.Fatal("log level whitelist")
	}
	// Subscription logs: only subscription jobs, no scan/checkin rows.
	if got := logBranchWhere("job", "subs", "ALL", true); got != "WHERE job IN ('subs-run','subs-brief','radar','pt-subs')" {
		t.Fatalf("subs job where = %q", got)
	}
	if got := logBranchWhere("scan", "subs", "ALL", true); got != "WHERE false" {
		t.Fatalf("subs scan where = %q", got)
	}
	// ERROR level: failed/timeout jobs, failed scans, failed check-ins.
	if got := logBranchWhere("job", "global", "ERROR", true); got != "WHERE status IN ('failed','timeout')" {
		t.Fatalf("error job where = %q", got)
	}
	// Check-in rows whitelist live sources only: history from a
	// removed source must not surface as ERROR/签到失败.
	live := "source IN ('p115','hdhaven','jying')"
	if got := logBranchWhere("checkin", "global", "ERROR", true); got != "WHERE "+live+" AND NOT success" {
		t.Fatalf("error checkin where = %q", got)
	}
	// PT check-ins have no source column: c.success, no whitelist.
	if got := logBranchWhere("pt-checkin", "global", "ERROR", true); got != "WHERE NOT c.success" {
		t.Fatalf("error pt-checkin where = %q", got)
	}
	if got := logBranchWhere("pt-checkin", "global", "ALL", true); got != "" {
		t.Fatalf("pt-checkin show-all where = %q", got)
	}
	if got := logBranchWhere("pt-checkin", "subs", "ALL", true); got != "WHERE false" {
		t.Fatalf("subs pt-checkin where = %q", got)
	}
	// Cancelled (shutdown/deploy interrupt) is INFO, never
	// WARNING, and hidden on the default view even when slow;
	// real failures stay ERROR.
	if got := logBranchWhere("job", "global", "WARNING", true); got != "WHERE false" {
		t.Fatalf("warning job where = %q", got)
	}
	if got := logBranchWhere("job", "global", "INFO", true); got != "WHERE status IN ('success','running','cancelled')" {
		t.Fatalf("info job where = %q", got)
	}
	if got := logBranchWhere("scan", "global", "WARNING", true); got != "WHERE status='partial'" {
		t.Fatalf("warning scan where = %q", got)
	}
	if got := logBranchWhere("job", "global", "ALL", false); !contains(got, "status <> 'cancelled'") {
		t.Fatalf("cancelled not hidden by default: %q", got)
	}
	// Routine guard still applies by default on the global view.
	if got := logBranchWhere("job", "global", "ALL", false); got == "" {
		t.Fatal("routine guard missing")
	}
	// Check-in successes are routine too: hidden on the default
	// global view (they used to flood it and survive 清空日志）,
	// shown under 签到日志 and 查看全部.
	if got := logBranchWhere("checkin", "global", "ALL", false); got != "WHERE "+live+" AND NOT success" {
		t.Fatalf("global checkin routine where = %q", got)
	}
	if got := logBranchWhere("checkin", "global", "ALL", true); got != "WHERE "+live {
		t.Fatalf("global checkin show-all where = %q", got)
	}
	if got := logBranchWhere("checkin", "checkin", "ALL", false); got != "WHERE "+live {
		t.Fatalf("checkin type where = %q", got)
	}
}

func TestClearLogTables(t *testing.T) {
	conds := map[string]string{}
	for _, tb := range clearLogTables("global") {
		conds[tb.name] = tb.cond
	}
	// Global clear removes old check-in rows (the displayed log)
	// but never today's, the idempotency guard.
	for _, name := range []string{"checkin_records", "pt_checkins"} {
		if conds[name] != `date < (now() AT TIME ZONE 'Asia/Shanghai')::date` {
			t.Fatalf("global %s cond = %q", name, conds[name])
		}
	}
	conds = map[string]string{}
	for _, tb := range clearLogTables("subs") {
		conds[tb.name] = tb.cond
	}
	if conds["checkin_records"] != "false" || conds["scan_runs"] != "false" {
		t.Fatalf("subs clear must not touch scan/checkin: %v", conds)
	}
	conds = map[string]string{}
	for _, tb := range clearLogTables("error") {
		conds[tb.name] = tb.cond
	}
	if conds["checkin_records"] !=
		`date < (now() AT TIME ZONE 'Asia/Shanghai')::date AND NOT success` {
		t.Fatalf("error checkin cond = %q", conds["checkin_records"])
	}
}
