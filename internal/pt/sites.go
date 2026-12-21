package pt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Site CRUD over pt_sites (migration v4). Cookies live in settings
// as encrypted secrets (pt_site_cookie_{id}); Site only ever
// reports HasCookie.

func (s *Service) requireStore() error {
	if s.Store == nil {
		return errors.New("pt: store 未配置")
	}
	return nil
}

func scanSite(row pgx.Row) (Site, error) {
	var site Site
	err := row.Scan(&site.ID, &site.Name, &site.BaseURL, &site.Enabled,
		&site.CreatedAt, &site.UpdatedAt)
	return site, err
}

const siteCols = `id, name, base_url, enabled, created_at, updated_at`

func (s *Service) fillHasCookie(ctx context.Context, sites []Site) {
	if s.Settings == nil {
		return
	}
	for i := range sites {
		sites[i].HasCookie = s.cookie(ctx, sites[i].ID) != ""
	}
}

// ListSites returns sites ordered by id; enabledOnly filters to
// enabled ones (search/check-in working set).
func (s *Service) ListSites(ctx context.Context, enabledOnly bool) ([]Site, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	q := `SELECT ` + siteCols + ` FROM pt_sites`
	if enabledOnly {
		q += ` WHERE enabled`
	}
	q += ` ORDER BY id`
	rows, err := s.Store.Pool().Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Site{}
	for rows.Next() {
		site, err := scanSite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, site)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.fillHasCookie(ctx, out)
	return out, nil
}

// GetSite returns one site, or pgx.ErrNoRows.
func (s *Service) GetSite(ctx context.Context, id int64) (Site, error) {
	if err := s.requireStore(); err != nil {
		return Site{}, err
	}
	site, err := scanSite(s.Store.Pool().QueryRow(ctx,
		`SELECT `+siteCols+` FROM pt_sites WHERE id=$1`, id))
	if err != nil {
		return Site{}, err
	}
	sites := []Site{site}
	s.fillHasCookie(ctx, sites)
	return sites[0], nil
}

// CreateSite inserts a site. baseURL is normalized (bare domain →
// https). A non-empty cookie is stored encrypted.
func (s *Service) CreateSite(ctx context.Context, name, baseURL string, enabled bool, cookie string) (Site, error) {
	if err := s.requireStore(); err != nil {
		return Site{}, err
	}
	name = strings.TrimSpace(name)
	baseURL = NormalizeBaseURL(baseURL)
	if name == "" || baseURL == "" {
		return Site{}, fmt.Errorf("%w: 站点名称与地址不能为空", ErrInvalid)
	}
	site, err := scanSite(s.Store.Pool().QueryRow(ctx, `
INSERT INTO pt_sites(name, base_url, enabled) VALUES($1,$2,$3)
RETURNING `+siteCols, name, baseURL, enabled))
	if err != nil {
		return Site{}, err
	}
	if strings.TrimSpace(cookie) != "" {
		if err := s.SetSiteCookie(ctx, site.ID, cookie); err != nil {
			return site, err
		}
		site.HasCookie = true
	}
	return site, nil
}

// DeleteSite removes a site (check-ins cascade) and its cookie.
func (s *Service) DeleteSite(ctx context.Context, id int64) error {
	if err := s.requireStore(); err != nil {
		return err
	}
	tag, err := s.Store.Pool().Exec(ctx, `DELETE FROM pt_sites WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	if s.Settings != nil {
		_ = s.Settings.Delete(ctx, CookieKey(id))
	}
	return nil
}

// SetSiteCookie stores (encrypted) or clears (empty) a site cookie.
func (s *Service) SetSiteCookie(ctx context.Context, siteID int64, cookie string) error {
	if s.Settings == nil {
		return errors.New("pt: settings 未配置")
	}
	cookie = strings.TrimSpace(cookie)
	if cookie == "" {
		return s.Settings.Delete(ctx, CookieKey(siteID))
	}
	return s.Settings.SetSecret(ctx, CookieKey(siteID), cookie)
}

// PTSub is one PT subscription row (pt_subs). Status: following /
// completed / paused.
type PTSub struct {
	ID            int64      `json:"id"`
	Title         string     `json:"title"`
	TMDBID        int64      `json:"tmdb_id"`
	Season        int        `json:"season"`
	TotalEpisodes int        `json:"total_episodes"`
	Status        string     `json:"status"`
	LastCheckedAt *time.Time `json:"last_checked_at,omitempty"`
	NextCheckAt   *time.Time `json:"next_check_at,omitempty"`
	FailStreak    int        `json:"fail_streak"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

const subCols = `id, title, tmdb_id, season, total_episodes, status,
	last_checked_at, next_check_at, fail_streak, created_at, updated_at`

func scanSub(row pgx.Row) (PTSub, error) {
	var sub PTSub
	err := row.Scan(&sub.ID, &sub.Title, &sub.TMDBID, &sub.Season,
		&sub.TotalEpisodes, &sub.Status, &sub.LastCheckedAt,
		&sub.NextCheckAt, &sub.FailStreak, &sub.CreatedAt, &sub.UpdatedAt)
	return sub, err
}

// CreateSub inserts a subscription in following state, due now.
func (s *Service) CreateSub(ctx context.Context, sub PTSub) (PTSub, error) {
	if err := s.requireStore(); err != nil {
		return PTSub{}, err
	}
	if sub.Status == "" {
		sub.Status = "following"
	}
	if _, err := mergeSubUpdate(sub, SubUpdate{}); err != nil {
		return PTSub{}, err
	}
	return scanSub(s.Store.Pool().QueryRow(ctx, `
INSERT INTO pt_subs(title, tmdb_id, season, total_episodes, status, next_check_at)
VALUES($1,$2,$3,$4,$5,now()) RETURNING `+subCols,
		strings.TrimSpace(sub.Title), sub.TMDBID, sub.Season,
		sub.TotalEpisodes, sub.Status))
}

// GetSub returns one subscription, or pgx.ErrNoRows.
func (s *Service) GetSub(ctx context.Context, id int64) (PTSub, error) {
	if err := s.requireStore(); err != nil {
		return PTSub{}, err
	}
	return scanSub(s.Store.Pool().QueryRow(ctx,
		`SELECT `+subCols+` FROM pt_subs WHERE id=$1`, id))
}

// ListSubs returns all subscriptions, newest first.
func (s *Service) ListSubs(ctx context.Context) ([]PTSub, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	rows, err := s.Store.Pool().Query(ctx,
		`SELECT `+subCols+` FROM pt_subs ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PTSub{}
	for rows.Next() {
		sub, err := scanSub(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

// DueSubs returns following subscriptions whose next check is due
// (next_check_at null or past), oldest-due first.
func (s *Service) DueSubs(ctx context.Context) ([]PTSub, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	rows, err := s.Store.Pool().Query(ctx, `
SELECT `+subCols+` FROM pt_subs
WHERE status='following' AND (next_check_at IS NULL OR next_check_at <= now())
ORDER BY next_check_at NULLS FIRST, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PTSub{}
	for rows.Next() {
		sub, err := scanSub(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

// updateSubState persists a check outcome (status/timing/streak).
func (s *Service) updateSubState(ctx context.Context, id int64, status string, lastChecked time.Time, nextCheck *time.Time, failStreak int) error {
	if s.Store == nil || id == 0 {
		return nil
	}
	_, err := s.Store.Pool().Exec(ctx, `
UPDATE pt_subs SET status=$2, last_checked_at=$3, next_check_at=$4,
	fail_streak=$5, updated_at=now() WHERE id=$1`,
		id, status, lastChecked, nextCheck, failStreak)
	if err != nil {
		return fmt.Errorf("pt: 更新订阅状态: %w", err)
	}
	return nil
}

// --- A组 CRUD completion (2026-12-20): edit/pause/delete --------
// These are plain record management: they never search, check in
// or push, and never touch the pt_enabled master switch.

// SiteUpdate is a partial site edit; nil fields keep stored
// values. Cookie is write-only: a non-empty value replaces the
// stored secret, empty/nil leaves it, ClearCookie deletes it.
type SiteUpdate struct {
	Name        *string `json:"name"`
	BaseURL     *string `json:"base_url"`
	Enabled     *bool   `json:"enabled"`
	Cookie      *string `json:"cookie"`
	ClearCookie bool    `json:"clear_cookie"`
}

// UpdateSite applies a partial edit and returns the site (cookie
// never echoed; HasCookie only). pgx.ErrNoRows when missing.
func (s *Service) UpdateSite(ctx context.Context, id int64, up SiteUpdate) (Site, error) {
	if err := s.requireStore(); err != nil {
		return Site{}, err
	}
	site, err := s.GetSite(ctx, id)
	if err != nil {
		return Site{}, err
	}
	if up.Name != nil {
		site.Name = strings.TrimSpace(*up.Name)
	}
	if up.BaseURL != nil {
		site.BaseURL = NormalizeBaseURL(*up.BaseURL)
	}
	if up.Enabled != nil {
		site.Enabled = *up.Enabled
	}
	if site.Name == "" || site.BaseURL == "" {
		return Site{}, fmt.Errorf("%w: 站点名称与地址不能为空", ErrInvalid)
	}
	updated, err := scanSite(s.Store.Pool().QueryRow(ctx, `
UPDATE pt_sites SET name=$2, base_url=$3, enabled=$4, updated_at=now()
WHERE id=$1 RETURNING `+siteCols, id, site.Name, site.BaseURL, site.Enabled))
	if err != nil {
		return Site{}, err
	}
	switch {
	case up.ClearCookie:
		if err := s.SetSiteCookie(ctx, id, ""); err != nil {
			return Site{}, err
		}
	case up.Cookie != nil && strings.TrimSpace(*up.Cookie) != "":
		if err := s.SetSiteCookie(ctx, id, *up.Cookie); err != nil {
			return Site{}, err
		}
	}
	sites := []Site{updated}
	s.fillHasCookie(ctx, sites)
	return sites[0], nil
}

// SubUpdate is a partial subscription edit; nil fields keep
// stored values.
type SubUpdate struct {
	Title         *string `json:"title"`
	TMDBID        *int64  `json:"tmdb_id"`
	Season        *int    `json:"season"`
	TotalEpisodes *int    `json:"total_episodes"`
	Status        *string `json:"status"`
}

// ValidSubStatus reports whether status is a known PT sub state.
func ValidSubStatus(status string) bool {
	switch status {
	case "following", "paused", "completed":
		return true
	}
	return false
}

// mergeSubUpdate applies up onto sub and validates. Pure.
func mergeSubUpdate(sub PTSub, up SubUpdate) (PTSub, error) {
	if up.Title != nil {
		sub.Title = strings.TrimSpace(*up.Title)
	}
	if up.TMDBID != nil {
		sub.TMDBID = *up.TMDBID
	}
	if up.Season != nil {
		sub.Season = *up.Season
	}
	if up.TotalEpisodes != nil {
		sub.TotalEpisodes = *up.TotalEpisodes
	}
	if up.Status != nil {
		sub.Status = strings.ToLower(strings.TrimSpace(*up.Status))
	}
	if sub.Title == "" {
		return sub, fmt.Errorf("%w: 订阅标题不能为空", ErrInvalid)
	}
	if sub.TMDBID < 0 || sub.Season < 0 || sub.TotalEpisodes < 0 {
		return sub, fmt.Errorf("%w: tmdb_id/season/total_episodes 不能为负数", ErrInvalid)
	}
	if !ValidSubStatus(sub.Status) {
		return sub, fmt.Errorf("%w: status 必须是 following、paused 或 completed", ErrInvalid)
	}
	return sub, nil
}

// UpdateSub applies a partial edit. Resuming (paused/completed ->
// following) makes the sub due immediately; pausing keeps its
// schedule fields so resume is lossless.
func (s *Service) UpdateSub(ctx context.Context, id int64, up SubUpdate) (PTSub, error) {
	if err := s.requireStore(); err != nil {
		return PTSub{}, err
	}
	cur, err := s.GetSub(ctx, id)
	if err != nil {
		return PTSub{}, err
	}
	sub, err := mergeSubUpdate(cur, up)
	if err != nil {
		return PTSub{}, err
	}
	resume := cur.Status != "following" && sub.Status == "following"
	return scanSub(s.Store.Pool().QueryRow(ctx, `
UPDATE pt_subs SET title=$2, tmdb_id=$3, season=$4, total_episodes=$5,
	status=$6,
	next_check_at=CASE WHEN $7 THEN now() ELSE next_check_at END,
	updated_at=now()
WHERE id=$1 RETURNING `+subCols,
		id, sub.Title, sub.TMDBID, sub.Season, sub.TotalEpisodes,
		sub.Status, resume))
}

// SetSubStatus pauses/resumes/completes one subscription.
func (s *Service) SetSubStatus(ctx context.Context, id int64, status string) (PTSub, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if !ValidSubStatus(status) {
		return PTSub{}, fmt.Errorf("%w: status 必须是 following、paused 或 completed", ErrInvalid)
	}
	return s.UpdateSub(ctx, id, SubUpdate{Status: &status})
}

// DeleteSub removes one subscription (download ledger rows keep
// their history via ON DELETE SET NULL). pgx.ErrNoRows when missing.
func (s *Service) DeleteSub(ctx context.Context, id int64) error {
	if err := s.requireStore(); err != nil {
		return err
	}
	tag, err := s.Store.Pool().Exec(ctx, `DELETE FROM pt_subs WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}
