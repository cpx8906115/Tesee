package ai

// Tool whitelist. Read tools are fixed parameterized SELECTs; write
// tools only create confirm cards. Anything the model invents
// outside this list is refused and reported back to it as an error.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/auth"
)

func def(name, desc, params string) toolDef {
	var d toolDef
	d.Type = "function"
	d.Function.Name = name
	d.Function.Description = desc
	d.Function.Parameters = json.RawMessage(params)
	return d
}

const noParams = `{"type":"object","properties":{}}`

func (s *Service) toolDefs() []toolDef {
	defs := []toolDef{
		def("library_stats", "媒体库统计：各类型条目数、各库条目数、订阅与 PT 站点数", noParams),
		def("search_library", "按名称搜索媒体库条目",
			`{"type":"object","properties":{"query":{"type":"string"},"type":{"type":"string","enum":["movie","series","episode"]},"limit":{"type":"integer","minimum":1,"maximum":50}},"required":["query"]}`),
		def("subscription_status", "订阅状态（云盘订阅与 PT 订阅）",
			`{"type":"object","properties":{"status":{"type":"string","enum":["following","paused","completed"]},"limit":{"type":"integer","minimum":1,"maximum":50}}}`),
		def("recent_activity", "最近的转存/解锁/归档/播放记录",
			`{"type":"object","properties":{"kind":{"type":"string","enum":["transfer","unlock","archive","play"]},"limit":{"type":"integer","minimum":1,"maximum":50}}}`),
		def("checkin_status", "今日签到状态（云盘与 PT）", noParams),
		def("propose_subscription_status", "提议暂停/恢复一个订阅（生成确认卡，不直接执行）",
			`{"type":"object","properties":{"id":{"type":"integer"},"status":{"type":"string","enum":["paused","following"]}},"required":["id","status"]}`),
		def("propose_mark_played", "提议把条目标记为已看/未看（生成确认卡，不直接执行）",
			`{"type":"object","properties":{"item_id":{"type":"integer"},"played":{"type":"boolean"}},"required":["item_id","played"]}`),
	}
	if s.scan != nil {
		defs = append(defs, def("propose_scan_library", "提议扫描一个媒体库（生成确认卡，不直接执行）",
			`{"type":"object","properties":{"library_id":{"type":"integer"}},"required":["library_id"]}`))
	}
	return defs
}

var readTools = map[string]bool{
	"library_stats": true, "search_library": true,
	"subscription_status": true, "recent_activity": true,
	"checkin_status": true,
}

var writeTools = map[string]bool{
	"propose_subscription_status": true,
	"propose_mark_played":         true,
	"propose_scan_library":        true,
}

// dispatchTool executes a read tool or registers a confirm card.
// The returned string is fed back to the model as the tool result.
func (s *Service) dispatchTool(ctx context.Context, call toolCall) (string, ToolTrace, *confirmCard) {
	name := call.Function.Name
	args := json.RawMessage(call.Function.Arguments)
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	switch {
	case readTools[name]:
		out, err := s.runReadTool(ctx, name, args)
		if err != nil {
			return toolError(err), ToolTrace{Name: name, OK: false, Detail: err.Error()}, nil
		}
		raw, _ := json.Marshal(out)
		return string(raw), ToolTrace{Name: name, OK: true}, nil
	case writeTools[name]:
		card, err := s.propose(ctx, name, args)
		if err != nil {
			return toolError(err), ToolTrace{Name: name, OK: false, Detail: err.Error()}, nil
		}
		return fmt.Sprintf(`{"status":"confirm_card_created","card_id":%q,"summary":%q,"note":"not executed; waiting for admin confirmation in the UI"}`,
				card.ID, card.Summary),
			ToolTrace{Name: name, OK: true, Detail: "confirm card"}, card
	default:
		err := fmt.Errorf("tool %q is not in the whitelist", name)
		return toolError(err), ToolTrace{Name: name, OK: false, Detail: err.Error()}, nil
	}
}

func toolError(err error) string {
	raw, _ := json.Marshal(map[string]string{"error": err.Error()})
	return string(raw)
}

func clampLimit(n, def int) int {
	if n <= 0 {
		return def
	}
	if n > 50 {
		return 50
	}
	return n
}

// --- read tools ---------------------------------------------------------

func (s *Service) runReadTool(ctx context.Context, name string, args json.RawMessage) (any, error) {
	pool := s.store.Pool()
	switch name {
	case "library_stats":
		byType := map[string]int{}
		rows, err := pool.Query(ctx, `SELECT type, count(*) FROM items GROUP BY type`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var typ string
			var n int
			if err := rows.Scan(&typ, &n); err != nil {
				rows.Close()
				return nil, err
			}
			byType[typ] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		type lib struct {
			ID    int64  `json:"id"`
			Name  string `json:"name"`
			Type  string `json:"type"`
			Items int    `json:"items"`
		}
		libs := []lib{}
		rows, err = pool.Query(ctx, `
SELECT l.id, l.name, l.type, count(i.id) FILTER (WHERE i.type IN ('movie','series'))
FROM libraries l LEFT JOIN items i ON i.library_id = l.id
GROUP BY l.id ORDER BY l.id`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var l lib
			if err := rows.Scan(&l.ID, &l.Name, &l.Type, &l.Items); err != nil {
				rows.Close()
				return nil, err
			}
			libs = append(libs, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		var subsFollowing, subsTotal, ptSites int
		if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status='following'), count(*) FROM subscriptions`).
			Scan(&subsFollowing, &subsTotal); err != nil {
			slog.Default().Warn("ai library stats subs count failed", "err", err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pt_sites WHERE enabled`).Scan(&ptSites); err != nil {
			slog.Default().Warn("ai library stats pt count failed", "err", err)
		}
		return map[string]any{
			"items_by_type": byType, "libraries": libs,
			"subscriptions_following": subsFollowing,
			"subscriptions_total":     subsTotal, "pt_sites_enabled": ptSites,
		}, nil

	case "search_library":
		var a struct {
			Query string `json:"query"`
			Type  string `json:"type"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, err
		}
		q := strings.TrimSpace(a.Query)
		if q == "" {
			return nil, errors.New("query required")
		}
		esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
		rows, err := pool.Query(ctx, `
SELECT i.id, i.name, i.type, i.year, i.community_rating,
       (SELECT count(*) FROM (SELECT DISTINCT e.season_no, e.episode_no,
          CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END
        FROM items e JOIN items g ON g.id=e.series_id AND g.type='series'
        WHERE e.type='episode' AND e.missing_rounds=0 AND i.type='series' AND (
          (i.tmdb_id>0 AND g.library_id=i.library_id AND g.tmdb_id=i.tmdb_id)
          OR (i.tmdb_id=0 AND g.id=i.id))) d)
FROM items i
WHERE i.name ILIKE '%' || $1 || '%' ESCAPE '\'
  AND ($2 = '' OR i.type = $2)
  AND i.type IN ('movie','series','episode')
ORDER BY i.added_at DESC LIMIT $3`, esc, a.Type, clampLimit(a.Limit, 20))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		type hit struct {
			ID       int64   `json:"id"`
			Name     string  `json:"name"`
			Type     string  `json:"type"`
			Year     int     `json:"year,omitempty"`
			Rating   float64 `json:"rating,omitempty"`
			Episodes int     `json:"episodes,omitempty"`
		}
		hits := []hit{}
		for rows.Next() {
			var h hit
			if err := rows.Scan(&h.ID, &h.Name, &h.Type, &h.Year, &h.Rating, &h.Episodes); err != nil {
				return nil, err
			}
			hits = append(hits, h)
		}
		return map[string]any{"results": hits}, rows.Err()

	case "subscription_status":
		var a struct {
			Status string `json:"status"`
			Limit  int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, err
		}
		type sub struct {
			ID       int64      `json:"id"`
			Title    string     `json:"title"`
			Status   string     `json:"status"`
			Season   int        `json:"season,omitempty"`
			Total    int        `json:"total_episodes,omitempty"`
			Next     *time.Time `json:"next_check_at,omitempty"`
			Failures int        `json:"fail_streak,omitempty"`
		}
		collect := func(query string) ([]sub, error) {
			rows, err := pool.Query(ctx, query, a.Status, clampLimit(a.Limit, 20))
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			out := []sub{}
			for rows.Next() {
				var v sub
				if err := rows.Scan(&v.ID, &v.Title, &v.Status, &v.Season,
					&v.Total, &v.Next, &v.Failures); err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			return out, rows.Err()
		}
		subs, err := collect(`
SELECT id, title, status, season, total_episodes, next_check_at, fail_streak
FROM subscriptions WHERE ($1 = '' OR status = $1)
ORDER BY updated_at DESC LIMIT $2`)
		if err != nil {
			return nil, err
		}
		ptSubs, err := collect(`
SELECT id, title, status, season, total_episodes, next_check_at, fail_streak
FROM pt_subs WHERE ($1 = '' OR status = $1)
ORDER BY updated_at DESC LIMIT $2`)
		if err != nil {
			return nil, err
		}
		return map[string]any{"subscriptions": subs, "pt_subscriptions": ptSubs}, nil

	case "recent_activity":
		var a struct {
			Kind  string `json:"kind"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, err
		}
		queries := map[string]string{
			"transfer": `SELECT 'transfer', title, status, created_at FROM transfer_records WHERE NOT hidden`,
			"unlock":   `SELECT 'unlock', title, status, created_at FROM unlock_ledger WHERE NOT hidden`,
			"archive":  `SELECT 'archive', title, status, created_at FROM archive_records WHERE NOT hidden`,
			"play": `SELECT 'play', COALESCE(i.name,''), p.event, p.created_at
			         FROM play_records p LEFT JOIN items i ON i.id = p.item_id`,
		}
		var parts []string
		if q, ok := queries[a.Kind]; ok {
			parts = []string{q}
		} else {
			for _, k := range []string{"transfer", "unlock", "archive", "play"} {
				parts = append(parts, queries[k])
			}
		}
		lim := clampLimit(a.Limit, 20)
		for i, part := range parts {
			parts[i] = "SELECT * FROM (" + part + " ORDER BY 4 DESC LIMIT $1) b"
		}
		rows, err := pool.Query(ctx, strings.Join(parts, " UNION ALL ")+
			" ORDER BY 4 DESC LIMIT $1", lim)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		type rec struct {
			Kind   string    `json:"kind"`
			Title  string    `json:"title"`
			Status string    `json:"status"`
			At     time.Time `json:"at"`
		}
		out := []rec{}
		for rows.Next() {
			var v rec
			if err := rows.Scan(&v.Kind, &v.Title, &v.Status, &v.At); err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return map[string]any{"records": out}, rows.Err()

	case "checkin_status":
		rows, err := pool.Query(ctx, `
SELECT source, success, detail FROM checkin_records
WHERE date = (now() AT TIME ZONE 'Asia/Shanghai')::date ORDER BY source`)
		if err != nil {
			return nil, err
		}
		type rec struct {
			Source  string `json:"source"`
			Success bool   `json:"success"`
			Detail  string `json:"detail,omitempty"`
		}
		cloud := []rec{}
		for rows.Next() {
			var v rec
			if err := rows.Scan(&v.Source, &v.Success, &v.Detail); err != nil {
				rows.Close()
				return nil, err
			}
			cloud = append(cloud, v)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows, err = pool.Query(ctx, `
SELECT COALESCE(s.name,''), c.success, c.detail
FROM pt_checkins c LEFT JOIN pt_sites s ON s.id = c.site_id
WHERE c.date = (now() AT TIME ZONE 'Asia/Shanghai')::date ORDER BY 1`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		pt := []rec{}
		for rows.Next() {
			var v rec
			if err := rows.Scan(&v.Source, &v.Success, &v.Detail); err != nil {
				return nil, err
			}
			pt = append(pt, v)
		}
		return map[string]any{"cloud": cloud, "pt": pt}, rows.Err()
	}
	return nil, fmt.Errorf("unknown read tool %q", name)
}

// --- confirm cards --------------------------------------------------------

// ConfirmCard is a proposed write, shown to the admin. Nothing has
// executed yet.
type ConfirmCard struct {
	ID        string    `json:"id"`
	Action    string    `json:"action"`
	Summary   string    `json:"summary"`
	ExpiresAt time.Time `json:"expires_at"`
}

type confirmCard struct {
	ConfirmCard
	args json.RawMessage
}

func (c *confirmCard) Public() ConfirmCard { return c.ConfirmCard }

func (s *Service) propose(ctx context.Context, name string, args json.RawMessage) (*confirmCard, error) {
	pool := s.store.Pool()
	var summary string
	switch name {
	case "propose_subscription_status":
		var a struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, err
		}
		if a.Status != "paused" && a.Status != "following" {
			return nil, errors.New("status must be paused or following")
		}
		var title, cur string
		err := pool.QueryRow(ctx, `SELECT title, status FROM subscriptions WHERE id=$1`, a.ID).
			Scan(&title, &cur)
		if err != nil {
			return nil, fmt.Errorf("subscription %d not found", a.ID)
		}
		verb := "暂停"
		if a.Status == "following" {
			verb = "恢复"
		}
		summary = fmt.Sprintf("%s订阅「%s」（当前 %s）", verb, title, cur)
	case "propose_mark_played":
		var a struct {
			ItemID int64 `json:"item_id"`
			Played bool  `json:"played"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, err
		}
		var itemName, typ string
		err := pool.QueryRow(ctx, `SELECT name, type FROM items WHERE id=$1`, a.ItemID).
			Scan(&itemName, &typ)
		if err != nil {
			return nil, fmt.Errorf("item %d not found", a.ItemID)
		}
		verb := "标为已看"
		if !a.Played {
			verb = "标为未看"
		}
		summary = fmt.Sprintf("把「%s」%s", itemName, verb)
	case "propose_scan_library":
		if s.scan == nil {
			return nil, errors.New("scan is not available")
		}
		var a struct {
			LibraryID int64 `json:"library_id"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, err
		}
		var libName string
		err := pool.QueryRow(ctx, `SELECT name FROM libraries WHERE id=$1`, a.LibraryID).
			Scan(&libName)
		if err != nil {
			return nil, fmt.Errorf("library %d not found", a.LibraryID)
		}
		summary = fmt.Sprintf("扫描媒体库「%s」", libName)
	default:
		return nil, fmt.Errorf("unknown write tool %q", name)
	}
	id, err := randomID()
	if err != nil {
		return nil, err
	}
	card := &confirmCard{
		ConfirmCard: ConfirmCard{
			ID: id, Action: name, Summary: summary,
			ExpiresAt: s.now().Add(confirmTTL),
		},
		args: append(json.RawMessage{}, args...),
	}
	s.mu.Lock()
	for k, c := range s.pending {
		if s.now().After(c.ExpiresAt) {
			delete(s.pending, k)
		}
	}
	s.pending[id] = card
	s.mu.Unlock()
	return card, nil
}

// Confirm executes a pending card exactly once. The card must be
// unexpired; execution uses the confirming admin's identity where
// the action is per-user (mark played).
func (s *Service) Confirm(ctx context.Context, id string) (string, error) {
	s.mu.Lock()
	card, ok := s.pending[id]
	if ok {
		delete(s.pending, id)
	}
	s.mu.Unlock()
	if !ok {
		return "", errors.New("confirm card not found or already used")
	}
	if s.now().After(card.ExpiresAt) {
		return "", errors.New("confirm card expired; ask again")
	}
	pool := s.store.Pool()
	switch card.Action {
	case "propose_subscription_status":
		var a struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(card.args, &a); err != nil {
			return "", err
		}
		tag, err := pool.Exec(ctx,
			`UPDATE subscriptions SET status=$2, updated_at=now() WHERE id=$1`,
			a.ID, a.Status)
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() == 0 {
			return "", errors.New("subscription no longer exists")
		}
	case "propose_mark_played":
		var a struct {
			ItemID int64 `json:"item_id"`
			Played bool  `json:"played"`
		}
		if err := json.Unmarshal(card.args, &a); err != nil {
			return "", err
		}
		user := auth.UserFromContext(ctx)
		if user == nil {
			return "", errors.New("no authenticated user")
		}
		_, err := pool.Exec(ctx, `
INSERT INTO play_states(user_id, item_id, played, updated_at)
VALUES($1, $2, $3, now())
ON CONFLICT(user_id, item_id) DO UPDATE
SET played=EXCLUDED.played, updated_at=now()`, user.ID, a.ItemID, a.Played)
		if err != nil {
			return "", err
		}
	case "propose_scan_library":
		var a struct {
			LibraryID int64 `json:"library_id"`
		}
		if err := json.Unmarshal(card.args, &a); err != nil {
			return "", err
		}
		if s.scan == nil {
			return "", errors.New("scan is not available")
		}
		if err := s.scan(ctx, a.LibraryID); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unknown action %q", card.Action)
	}
	return card.Summary, nil
}

// Cancel discards a pending card without executing it.
func (s *Service) Cancel(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pending[id]; !ok {
		return false
	}
	delete(s.pending, id)
	return true
}
