package pt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Daily attendance check-in (attendance.php), ported from Tesee:
// GET the page with the site cookie; already-checked-in wording
// counts as success; a pending page's form/link is submitted and
// the page re-checked. Results land in pt_checkins, one row per
// site+local date: success is terminal for the day (idempotent, no
// repeat site requests), failures are recorded with an attempt
// count (max 3/day, ≥30min apart, next day resets — Tesee口径).
// The table has no attempts/status columns, so detail carries a
// small JSON document with those fields.

const (
	checkinMaxAttemptsPerDay = 3
	checkinRetryMinInterval  = 30 * time.Minute
)

// Attendance is the parsed state of an attendance.php page.
// Status: ok / already / pending / needs_login / unknown / failed.
type Attendance struct {
	Status     string `json:"status"`
	Bonus      string `json:"bonus,omitempty"`
	StreakDays int    `json:"streak_days,omitempty"`
	Message    string `json:"message"`
	HasForm    bool   `json:"has_form,omitempty"`
}

var (
	alreadyStrongMarkers = []string{
		"您今天已经签到过了", "你今天已经签到过了", "今天已经签到",
		"今日已签到", "已经签到过了", "already checked in", "already signed",
	}
	successMarkers = []string{
		"签到成功", "成功签到", "本次签到", "签到奖励",
		"check-in successful", "checked in successfully",
	}
	bonusRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(?:获得|奖励|得到)\s*([\d,]+(?:\.\d+)?)\s*(?:个)?(?:魔力|积分|bonus|points)`),
		regexp.MustCompile(`(?i)(?:魔力值?|积分|bonus|points)\s*[:：]?\s*\+?\s*([\d,]+(?:\.\d+)?)`),
		regexp.MustCompile(`(?i)\+\s*([\d,]+(?:\.\d+)?)\s*(?:魔力|积分|bonus|points)`),
	}
	streakRe     = regexp.MustCompile(`(?i)(?:连续签到|连续|streak)[^0-9]{0,10}(\d+)\s*(?:天|days?)`)
	formRe       = regexp.MustCompile(`(?is)<form\b([^>]*)>(.*?)</form>`)
	actionRe     = regexp.MustCompile(`(?i)action\s*=\s*"([^"]*)"`)
	inputRe      = regexp.MustCompile(`(?is)<input\b([^>]*)>`)
	inputNameRe  = regexp.MustCompile(`(?i)name\s*=\s*"([^"]*)"`)
	inputTypeRe  = regexp.MustCompile(`(?i)type\s*=\s*"([^"]*)"`)
	inputValueRe = regexp.MustCompile(`(?i)value\s*=\s*"([^"]*)"`)
	attendLinkRe = regexp.MustCompile(`(?is)<a\b[^>]*href\s*=\s*"([^"]*attendance\.php[^"]*)"[^>]*>(.*?)</a>`)
)

// ParseAttendance classifies an attendance.php page. Pure.
func ParseAttendance(pageHTML string) Attendance {
	plain := stripTags(pageHTML)
	if loginPage(pageHTML) {
		return Attendance{Status: "needs_login", Message: "登录态失效，请更新 Cookie"}
	}
	bonus := ""
	for _, re := range bonusRes {
		if m := re.FindStringSubmatch(plain); m != nil {
			bonus = m[1]
			break
		}
	}
	streak := 0
	if m := streakRe.FindStringSubmatch(plain); m != nil {
		streak, _ = strconv.Atoi(m[1])
	}
	low := strings.ToLower(plain)
	for _, marker := range alreadyStrongMarkers {
		if strings.Contains(low, strings.ToLower(marker)) {
			return Attendance{Status: "already", Bonus: bonus, StreakDays: streak, Message: "今日已签到"}
		}
	}
	for _, marker := range successMarkers {
		if strings.Contains(low, strings.ToLower(marker)) {
			msg := "签到成功"
			if bonus != "" {
				msg += "，获得 " + bonus + " 魔力"
			}
			return Attendance{Status: "ok", Bonus: bonus, StreakDays: streak, Message: msg}
		}
	}
	if strings.Contains(plain, "已签到") {
		return Attendance{Status: "already", Bonus: bonus, StreakDays: streak, Message: "今日已签到"}
	}
	_, _, hasForm := findAttendanceForm(pageHTML)
	if !hasForm {
		_, hasForm = findAttendanceLink(pageHTML)
	}
	if hasForm || strings.Contains(plain, "签到") {
		return Attendance{Status: "pending", Bonus: bonus, StreakDays: streak,
			Message: "尚未签到", HasForm: hasForm}
	}
	return Attendance{Status: "unknown", Bonus: bonus, StreakDays: streak, Message: "未识别签到状态"}
}

// findAttendanceForm locates the check-in form (action contains
// attendance, or the body mentions 签到/check) and its fields.
func findAttendanceForm(pageHTML string) (string, url.Values, bool) {
	for _, m := range formRe.FindAllStringSubmatch(pageHTML, -1) {
		attrs, body := m[1], m[2]
		action := ""
		if am := actionRe.FindStringSubmatch(attrs); am != nil {
			action = html.UnescapeString(am[1])
		}
		plain := stripTags(body)
		if !strings.Contains(strings.ToLower(action), "attendance") &&
			!strings.Contains(plain, "签到") &&
			!strings.Contains(strings.ToLower(plain), "check") {
			continue
		}
		fields := url.Values{}
		for _, im := range inputRe.FindAllStringSubmatch(body, -1) {
			iattrs := im[1]
			nm := inputNameRe.FindStringSubmatch(iattrs)
			if nm == nil {
				continue
			}
			itype := "text"
			if tm := inputTypeRe.FindStringSubmatch(iattrs); tm != nil {
				itype = strings.ToLower(tm[1])
			}
			if (itype == "checkbox" || itype == "radio") &&
				!strings.Contains(strings.ToLower(iattrs), "checked") {
				continue
			}
			value := ""
			if vm := inputValueRe.FindStringSubmatch(iattrs); vm != nil {
				value = html.UnescapeString(vm[1])
			}
			fields.Set(html.UnescapeString(nm[1]), value)
		}
		return action, fields, true
	}
	return "", nil, false
}

func findAttendanceLink(pageHTML string) (string, bool) {
	for _, m := range attendLinkRe.FindAllStringSubmatch(pageHTML, -1) {
		href := html.UnescapeString(m[1])
		label := stripTags(m[2])
		if strings.Contains(href, "?") || strings.Contains(label, "签到") ||
			strings.Contains(strings.ToLower(label), "check") {
			return href, true
		}
	}
	return "", false
}

// attendance performs one site's check-in dance and returns the
// final parsed state (status ok/already/needs_login/failed).
func (s *Service) attendance(ctx context.Context, site Site) Attendance {
	// Per-request timeout: one hung site must not stall the job.
	req := func(method, path string, form url.Values) (int, []byte, error) {
		rctx, cancel := context.WithTimeout(ctx, s.checkinTimeout())
		defer cancel()
		return s.siteRequest(rctx, site, method, path, form)
	}
	get := func(path string) (Attendance, string, bool) {
		status, data, err := req(http.MethodGet, path, nil)
		if err != nil {
			return Attendance{Status: "failed", Message: err.Error()}, "", false
		}
		if status >= 400 {
			return Attendance{Status: "failed",
				Message: fmt.Sprintf("签到页返回 HTTP %d", status)}, "", false
		}
		return ParseAttendance(string(data)), string(data), true
	}
	state, page, ok := get("attendance.php")
	if !ok || state.Status == "ok" || state.Status == "already" || state.Status == "needs_login" {
		return state
	}
	// Pending: submit the form, else follow the GET link, then
	// re-check the page — the re-check is the verdict.
	if action, fields, has := findAttendanceForm(page); has {
		target := action
		if target == "" {
			target = "attendance.php"
		}
		status, data, err := req(http.MethodPost, target, fields)
		if err == nil && status < 400 {
			if st := ParseAttendance(string(data)); st.Status == "ok" || st.Status == "already" || st.Status == "needs_login" {
				return st
			}
		}
	} else if link, has := findAttendanceLink(page); has {
		if st, _, ok := get(link); ok && (st.Status == "ok" || st.Status == "already" || st.Status == "needs_login") {
			return st
		}
	}
	if st, _, ok := get("attendance.php"); ok &&
		(st.Status == "ok" || st.Status == "already" || st.Status == "needs_login") {
		return st
	}
	return Attendance{Status: "failed", Bonus: state.Bonus, StreakDays: state.StreakDays,
		Message: "签到未确认成功（站点签到页结构可能不同）", HasForm: state.HasForm}
}

// Checkin is one pt_checkins row plus its decoded detail.
type Checkin struct {
	ID         int64     `json:"id"`
	SiteID     int64     `json:"site_id"`
	SiteName   string    `json:"site_name,omitempty"`
	Date       string    `json:"date"` // local date, 2006-01-02
	Success    bool      `json:"success"`
	Status     string    `json:"status"` // ok/already/failed/needs_login
	Bonus      string    `json:"bonus,omitempty"`
	StreakDays int       `json:"streak_days,omitempty"`
	Message    string    `json:"message"`
	Attempts   int       `json:"attempts"`
	Skipped    bool      `json:"skipped,omitempty"` // idempotency/retry gate, no site request made
	CheckedAt  time.Time `json:"checked_at"`
	CreatedAt  time.Time `json:"created_at"`
}

type checkinDetail struct {
	Status     string    `json:"status"`
	Message    string    `json:"message"`
	Bonus      string    `json:"bonus,omitempty"`
	StreakDays int       `json:"streak_days,omitempty"`
	Attempts   int       `json:"attempts"`
	CheckedAt  time.Time `json:"checked_at"`
}

func (s *Service) today() time.Time {
	now := s.now().In(s.location())
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.location())
}

func (s *Service) getCheckin(ctx context.Context, siteID int64, date time.Time) (Checkin, bool, error) {
	var c Checkin
	var detail string
	var d time.Time
	err := s.Store.Pool().QueryRow(ctx, `
SELECT id, site_id, date, success, detail, created_at FROM pt_checkins
WHERE site_id=$1 AND date=$2`, siteID, date).Scan(
		&c.ID, &c.SiteID, &d, &c.Success, &detail, &c.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Checkin{}, false, nil
		}
		return Checkin{}, false, err
	}
	c.Date = d.Format("2006-01-02")
	var det checkinDetail
	if json.Unmarshal([]byte(detail), &det) == nil && det.Status != "" {
		c.Status, c.Message, c.Bonus = det.Status, det.Message, det.Bonus
		c.StreakDays, c.Attempts, c.CheckedAt = det.StreakDays, det.Attempts, det.CheckedAt
	} else {
		// Plain-text detail (foreign/legacy row).
		c.Message = detail
		c.Status = "failed"
		if c.Success {
			c.Status = "ok"
		}
		c.Attempts = 1
		c.CheckedAt = c.CreatedAt
	}
	return c, true, nil
}

// claimCheckin atomically consumes one attempt for site+date,
// mirroring the cloud check-in claim: insert a 'running' row, or
// bump attempts on a failed row only when under the daily cap
// and past the retry interval. Two concurrent runs (scheduler +
// manual) therefore cannot both hit the site. A crash after the
// claim leaves a 'running' row whose attempt is consumed and
// which becomes retryable after the interval — never a double
// sign-in. Returns (attempts, claimed, existing, err).
func (s *Service) claimCheckin(ctx context.Context, siteID int64,
	date, now time.Time) (int, bool, Checkin, error) {
	// Claim detail is built in SQL so attempts increments from
	// the stored value atomically. Legacy plain-text detail
	// counts as 1 attempt at created_at.
	det := checkinDetail{Status: "running", Message: "签到进行中",
		Attempts: 1, CheckedAt: now}
	raw, _ := json.Marshal(det)
	var attempts int
	err := s.Store.Pool().QueryRow(ctx, `
INSERT INTO pt_checkins(site_id, date, success, detail)
VALUES($1,$2,false,$3)
ON CONFLICT(site_id, date) DO UPDATE SET
  detail=jsonb_build_object(
    'status','running','message','签到进行中',
    'attempts', (CASE WHEN pt_checkins.detail LIKE '{%'
        THEN COALESCE((pt_checkins.detail::jsonb->>'attempts')::int,1)
        ELSE 1 END) + 1,
    'checked_at', $4::timestamptz)::text
WHERE NOT pt_checkins.success
  AND (CASE WHEN pt_checkins.detail LIKE '{%'
        THEN COALESCE((pt_checkins.detail::jsonb->>'attempts')::int,1)
        ELSE 1 END) < $5
  AND (CASE WHEN pt_checkins.detail LIKE '{%'
        AND pt_checkins.detail::jsonb->>'checked_at' IS NOT NULL
        THEN (pt_checkins.detail::jsonb->>'checked_at')::timestamptz
        ELSE pt_checkins.created_at END) <= $6
RETURNING (detail::jsonb->>'attempts')::int`,
		siteID, date, string(raw), now,
		checkinMaxAttemptsPerDay, now.Add(-checkinRetryMinInterval)).Scan(&attempts)
	if err == nil {
		return attempts, true, Checkin{}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, Checkin{}, err
	}
	existing, found, gerr := s.getCheckin(ctx, siteID, date)
	if gerr != nil || !found {
		return 0, false, existing, gerr
	}
	return existing.Attempts, false, existing, nil
}

// finishCheckin records the claimed attempt's outcome. Never
// downgrades a recorded success.
func (s *Service) finishCheckin(ctx context.Context, c Checkin, date time.Time) (Checkin, error) {
	det := checkinDetail{Status: c.Status, Message: c.Message, Bonus: c.Bonus,
		StreakDays: c.StreakDays, Attempts: c.Attempts, CheckedAt: c.CheckedAt}
	raw, _ := json.Marshal(det)
	err := s.Store.Pool().QueryRow(ctx, `
UPDATE pt_checkins SET success=$3, detail=$4
WHERE site_id=$1 AND date=$2 AND NOT success
RETURNING id, created_at`, c.SiteID, date, c.Success, string(raw)).Scan(&c.ID, &c.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			existing, _, gerr := s.getCheckin(ctx, c.SiteID, date)
			if gerr == nil {
				existing.SiteName = c.SiteName
				existing.Skipped = true
				return existing, nil
			}
		}
		return c, err
	}
	return c, nil
}

// CheckinSite runs one site's daily check-in. enabled is the
// caller-side write gate (cloud_write_enabled); when false it
// returns ErrWriteDisabled without touching the site or the DB.
// With a store, today's success short-circuits (idempotent) and
// failures respect the 3/day + 30min retry gates. Without a store
// the attendance dance runs unrecorded (tests/演练）.
func (s *Service) CheckinSite(ctx context.Context, enabled bool, site Site) (Checkin, error) {
	if !s.Enabled(ctx) {
		return Checkin{}, ErrDisabled
	}
	if !enabled {
		return Checkin{}, ErrWriteDisabled
	}
	date := s.today()
	now := s.now()
	attempts := 1
	if s.Store != nil && site.ID != 0 {
		var claimed bool
		var existing Checkin
		var err error
		attempts, claimed, existing, err = s.claimCheckin(ctx, site.ID, date, now)
		if err != nil {
			return Checkin{}, err
		}
		if !claimed {
			existing.SiteName = site.Name
			existing.Skipped = true
			switch {
			case existing.Success:
				if existing.Message == "" {
					existing.Message = "今日已签到"
				}
			case existing.Attempts >= checkinMaxAttemptsPerDay:
				existing.Message = fmt.Sprintf("今日签到已失败 %d 次，明日再试", existing.Attempts)
			case existing.Status == "running":
				existing.Message = "签到进行中（或上次未完成），30 分钟后可重试"
			default:
				existing.Message = "签到失败，30 分钟后重试"
			}
			return existing, nil
		}
	}
	state := s.attendance(ctx, site)
	c := Checkin{
		SiteID: site.ID, SiteName: site.Name,
		Date:    date.Format("2006-01-02"),
		Success: state.Status == "ok" || state.Status == "already",
		Status:  state.Status, Bonus: state.Bonus,
		StreakDays: state.StreakDays, Message: state.Message,
		Attempts: attempts, CheckedAt: now,
	}
	if s.Store != nil && site.ID != 0 {
		// Detached + retried: the site visit already happened;
		// losing the finish write would leave a 'running' row.
		var out Checkin
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			out, err = s.finishCheckin(bg, c, date)
			cancel()
			if err == nil {
				return out, nil
			}
		}
		return c, err
	}
	return c, nil
}

// ErrAllFailed: every site/subscription in an aggregate run
// failed. The per-item results are still returned; the error
// keeps the scheduler job from reporting a fake success.
var ErrAllFailed = errors.New("pt: 全部失败")

// CheckinAll checks in every enabled site sequentially (polite
// interval between sites). Individual failures are recorded in
// their Checkin rows; when every site failed the aggregate also
// returns ErrAllFailed (results still populated).
func (s *Service) CheckinAll(ctx context.Context, enabled bool) ([]Checkin, error) {
	if !s.Enabled(ctx) {
		return nil, ErrDisabled
	}
	if !enabled {
		return nil, ErrWriteDisabled
	}
	sites, err := s.ListSites(ctx, true)
	if err != nil {
		return nil, err
	}
	out := []Checkin{}
	for i, site := range sites {
		if i > 0 {
			s.sleepInterval(ctx)
		}
		c, err := s.CheckinSite(ctx, true, site)
		if err != nil {
			c = Checkin{SiteID: site.ID, SiteName: site.Name,
				Date: s.today().Format("2006-01-02"), Status: "failed",
				Message: err.Error(), CheckedAt: s.now()}
		}
		out = append(out, c)
	}
	if len(out) > 0 {
		anySuccess := false
		var msgs []string
		for _, c := range out {
			if c.Success {
				anySuccess = true
			} else if c.Message != "" {
				msgs = append(msgs, c.SiteName+": "+c.Message)
			}
		}
		if !anySuccess {
			return out, fmt.Errorf("%w: PT 签到全部失败（%d 个站点）：%s",
				ErrAllFailed, len(out), strings.Join(msgs, "；"))
		}
	}
	return out, nil
}

// ListCheckins returns one local date's check-in rows (default
// today) joined with site names.
func (s *Service) ListCheckins(ctx context.Context, date string) ([]Checkin, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	day := s.today()
	if strings.TrimSpace(date) != "" {
		parsed, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(date), s.location())
		if err != nil {
			return nil, errors.New("pt: date 格式应为 YYYY-MM-DD")
		}
		day = parsed
	}
	rows, err := s.Store.Pool().Query(ctx, `
SELECT c.id, c.site_id, COALESCE(s.name,''), c.date, c.success, c.detail, c.created_at
FROM pt_checkins c LEFT JOIN pt_sites s ON s.id=c.site_id
WHERE c.date=$1 ORDER BY c.site_id`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Checkin{}
	for rows.Next() {
		var c Checkin
		var detail string
		var d time.Time
		if err := rows.Scan(&c.ID, &c.SiteID, &c.SiteName, &d, &c.Success, &detail, &c.CreatedAt); err != nil {
			return nil, err
		}
		c.Date = d.Format("2006-01-02")
		var det checkinDetail
		if json.Unmarshal([]byte(detail), &det) == nil && det.Status != "" {
			c.Status, c.Message, c.Bonus = det.Status, det.Message, det.Bonus
			c.StreakDays, c.Attempts, c.CheckedAt = det.StreakDays, det.Attempts, det.CheckedAt
		} else {
			c.Message = detail
			c.Status = "failed"
			if c.Success {
				c.Status = "ok"
			}
			c.Attempts, c.CheckedAt = 1, c.CreatedAt
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
