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
		return Site{}, errors.New("pt: 站点名称与地址不能为空")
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

// UpdateSite edits name/base_url/enabled. Cookie is untouched (use
// SetSiteCookie; an empty cookie there clears it).
func (s *Service) UpdateSite(ctx context.Context, id int64, name, baseURL string, enabled bool) (Site, error) {
	if err := s.requireStore(); err != nil {
		return Site{}, err
	}
	name = strings.TrimSpace(name)
	baseURL = NormalizeBaseURL(baseURL)
	if name == "" || baseURL == "" {
		return Site{}, errors.New("pt: 站点名称与地址不能为空")
	}
	site, err := scanSite(s.Store.Pool().QueryRow(ctx, `
UPDATE pt_sites SET name=$2, base_url=$3, enabled=$4, updated_at=now()
WHERE id=$1 RETURNING `+siteCols, id, name, baseURL, enabled))
	if err != nil {
		return Site{}, err
	}
	sites := []Site{site}
	s.fillHasCookie(ctx, sites)
	return sites[0], nil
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
	if strings.TrimSpace(sub.Title) == "" {
		return PTSub{}, errors.New("pt: 订阅标题不能为空")
	}
	if sub.Status == "" {
		sub.Status = "following"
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

// UpdateSub edits the descriptive fields of a subscription.
func (s *Service) UpdateSub(ctx context.Context, sub PTSub) (PTSub, error) {
	if err := s.requireStore(); err != nil {
		return PTSub{}, err
	}
	if sub.Status == "" {
		sub.Status = "following"
	}
	return scanSub(s.Store.Pool().QueryRow(ctx, `
UPDATE pt_subs SET title=$2, tmdb_id=$3, season=$4, total_episodes=$5,
	status=$6, updated_at=now() WHERE id=$1 RETURNING `+subCols,
		sub.ID, strings.TrimSpace(sub.Title), sub.TMDBID, sub.Season,
		sub.TotalEpisodes, sub.Status))
}

// DeleteSub removes a subscription.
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
