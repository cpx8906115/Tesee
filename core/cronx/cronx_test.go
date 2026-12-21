package cronx

import (
	"testing"
	"time"
)

func TestParseAndNext(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	cases := []struct {
		expr string
		from string
		want string
	}{
		{"30 2 * * *", "2026-12-20T13:57:00+08:00", "2026-12-21T02:30:00+08:00"},
		{"30 2 * * *", "2026-12-20T02:29:00+08:00", "2026-12-20T02:30:00+08:00"},
		{"0 * * * *", "2026-12-20T13:57:00+08:00", "2026-12-20T14:00:00+08:00"},
		{"0 */6 * * *", "2026-12-20T13:57:00+08:00", "2026-12-20T18:00:00+08:00"},
		{"0 4 * * *", "2026-12-20T13:57:00+08:00", "2026-12-21T04:00:00+08:00"},
		// 2026-12-20 is a Sunday; next Monday 04:00 is 12-21.
		{"0 4 * * 1", "2026-12-20T13:57:00+08:00", "2026-12-21T04:00:00+08:00"},
		{"0 4 * * 7", "2026-12-20T13:57:00+08:00", "2026-12-27T04:00:00+08:00"},
		{"*/15 9-17 * * 1-5", "2026-12-20T13:57:00+08:00", "2026-12-21T09:00:00+08:00"},
		{"0 0 1,15 * *", "2026-12-20T13:57:00+08:00", "2027-01-01T00:00:00+08:00"},
		// dom+dow both restricted: OR semantics (1st OR Monday).
		{"0 0 1 * 1", "2026-12-20T13:57:00+08:00", "2026-12-21T00:00:00+08:00"},
		{"0 0 29 2 *", "2026-12-20T13:57:00+08:00", "2028-02-29T00:00:00+08:00"},
	}
	for _, c := range cases {
		e, err := Parse(c.expr)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.expr, err)
		}
		from, _ := time.Parse(time.RFC3339, c.from)
		got := e.Next(from.In(loc))
		if got.Format(time.RFC3339) != c.want {
			t.Errorf("%q from %s: got %s want %s", c.expr, c.from, got.Format(time.RFC3339), c.want)
		}
	}
}

func TestParseInvalid(t *testing.T) {
	for _, expr := range []string{
		"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *",
		"* * 0 * *", "* * * 13 *", "* * * * 8", "*/0 * * * *",
		"a b c d e", "5-2 * * * *", "1,,2 * * * *",
	} {
		if _, err := Parse(expr); err == nil {
			t.Errorf("Parse(%q) should fail", expr)
		}
	}
}
