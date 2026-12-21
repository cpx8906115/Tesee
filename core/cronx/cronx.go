// Package cronx parses standard 5-field cron expressions
// (minute hour day-of-month month day-of-week) and computes the
// next fire time. Supported field syntax: "*", "*/n", "a", "a-b",
// "a-b/n" and comma lists of those. Day-of-week accepts 0-7
// (0 and 7 both Sunday). When both day-of-month and day-of-week
// are restricted, a day matches when either matches (standard
// cron OR semantics).
package cronx

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Expr is a parsed cron expression.
type Expr struct {
	raw                     string
	minute, hour, dom, mon  map[int]bool
	dow                     map[int]bool
	domRestricted, dowRestr bool
}

// Parse validates and parses a 5-field cron expression.
func Parse(raw string) (*Expr, error) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron 表达式需 5 段（分 时 日 月 周），当前 %d 段", len(fields))
	}
	specs := []struct {
		name     string
		min, max int
	}{
		{"分钟", 0, 59}, {"小时", 0, 23}, {"日", 1, 31},
		{"月", 1, 12}, {"星期", 0, 7},
	}
	sets := make([]map[int]bool, 5)
	for i, f := range fields {
		set, err := parseField(f, specs[i].min, specs[i].max)
		if err != nil {
			return nil, fmt.Errorf("%s段 %q 无效：%w", specs[i].name, f, err)
		}
		sets[i] = set
	}
	// Normalize Sunday 7 -> 0.
	if sets[4][7] {
		sets[4][0] = true
		delete(sets[4], 7)
	}
	return &Expr{
		raw:           strings.Join(fields, " "),
		minute:        sets[0],
		hour:          sets[1],
		dom:           sets[2],
		mon:           sets[3],
		dow:           sets[4],
		domRestricted: fields[2] != "*",
		dowRestr:      fields[4] != "*",
	}, nil
}

func parseField(f string, min, max int) (map[int]bool, error) {
	set := map[int]bool{}
	for _, part := range strings.Split(f, ",") {
		if part == "" {
			return nil, fmt.Errorf("空段")
		}
		base, step := part, 1
		if i := strings.Index(part, "/"); i >= 0 {
			base = part[:i]
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("步长无效")
			}
			step = n
		}
		lo, hi := min, max
		switch {
		case base == "*":
		case strings.Contains(base, "-"):
			ab := strings.SplitN(base, "-", 2)
			a, err1 := strconv.Atoi(ab[0])
			b, err2 := strconv.Atoi(ab[1])
			if err1 != nil || err2 != nil || a > b {
				return nil, fmt.Errorf("范围无效")
			}
			lo, hi = a, b
		default:
			a, err := strconv.Atoi(base)
			if err != nil {
				return nil, fmt.Errorf("不是数字")
			}
			lo, hi = a, a
			if step > 1 {
				hi = max // "a/n" means a..max step n
			}
		}
		if lo < min || hi > max {
			return nil, fmt.Errorf("超出 %d-%d", min, max)
		}
		for v := lo; v <= hi; v += step {
			set[v] = true
		}
	}
	if len(set) == 0 {
		return nil, fmt.Errorf("无有效值")
	}
	return set, nil
}

// String returns the normalized expression.
func (e *Expr) String() string { return e.raw }

func (e *Expr) dayMatches(t time.Time) bool {
	domOK := e.dom[t.Day()]
	dowOK := e.dow[int(t.Weekday())]
	switch {
	case e.domRestricted && e.dowRestr:
		return domOK || dowOK
	case e.domRestricted:
		return domOK
	case e.dowRestr:
		return dowOK
	default:
		return true
	}
}

// Next returns the first fire time strictly after from, in
// from's location. It scans minute by minute up to ~5 years
// (covers Feb 29 schedules); an expression that can never fire
// (e.g. Feb 31 with restricted dom+dow=*) returns zero.
func (e *Expr) Next(from time.Time) time.Time {
	t := from.Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		if !e.mon[int(t.Month())] || !e.dayMatches(t) {
			// Skip to next local midnight.
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
			continue
		}
		if e.hour[t.Hour()] && e.minute[t.Minute()] {
			return t
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}
}
