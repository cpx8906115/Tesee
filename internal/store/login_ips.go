package store

// Seen-login-IP persistence for the new-IP login TG reminder
// (schema v56, internal/loginwatch). One row per (user, IP):
// first/last seen, last login surface, login count, and the
// alert accounting — alert_accounted marks rows whose new-IP
// alert is settled (sent/claimed, seeded silently on the
// user's first-ever recorded login, or suppressed while the
// feature/guest gate was off); notified_at stamps actual
// alert claims and drives the per-user cooldown. A pending
// row (alert_accounted=false) is an alert deferred by the
// cooldown: the next successful login after the cooldown
// claims and delivers it instead of dropping it.

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// LoginIPOutcome is RecordLoginIP's verdict for one login.
type LoginIPOutcome struct {
	// NewIP: this IP had no live row for the user (never seen,
	// or last seen beyond the max age and treated as new).
	NewIP bool
	// Seeded: the user had no rows at all, so this login only
	// seeds the seen set — no alert (first-ever login, and the
	// first login after upgrading to schema v56).
	Seeded bool
	// Notify: the caller must send the alert now. The claim is
	// already stamped (alert_accounted + notified_at=ClaimedAt)
	// so concurrent logins cannot double-send; on send failure
	// the caller releases it via ReleaseLoginIPClaim.
	Notify bool
	// FirstSeenAt is when this IP was first recorded (for a
	// cooldown-deferred alert, earlier than the delivery).
	FirstSeenAt time.Time
	// ClaimedAt is the notified_at stamp when Notify is true.
	ClaimedAt time.Time
}

// RecordLoginIP records one successful login from ip and
// decides, atomically per user (advisory xact lock), whether a
// new-IP alert is due:
//
//   - known live IP: last_seen/count bump; a pending deferred
//     alert is claimed once the per-user cooldown has passed.
//   - new IP with existing history: claimed immediately unless
//     another alert for this user was claimed within cooldown,
//     in which case it stays pending for a later login.
//   - first row ever for the user: seeded, never alerts.
//   - suppress (feature off / guest account): recorded and
//     marked accounted, so re-enabling never bursts a backlog.
//   - deferClaim (a send just failed): recorded, alert left
//     pending for a later login instead of re-claiming now.
//
// Rows unseen for longer than maxAge are pruned (a return from
// such an IP counts as new again), and the per-user set is
// capped at maxPerUser most-recent rows. now is injected so
// tests control the clock; production passes time.Now().
func (s *Store) RecordLoginIP(ctx context.Context, userID int64,
	ip, surface string, now time.Time,
	cooldown, maxAge time.Duration, maxPerUser int,
	suppress, deferClaim bool) (LoginIPOutcome, error) {
	var out LoginIPOutcome
	if maxPerUser < 1 {
		maxPerUser = 1
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// Serialize per user: seed detection, the cooldown check
	// and the claim must not interleave across concurrent
	// logins (two new IPs at once would otherwise both pass
	// the cooldown check and double-alert).
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"tesea:login-ip:"+strconv.FormatInt(userID, 10)); err != nil {
		return out, err
	}

	var total int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM user_login_ips WHERE user_id=$1`,
		userID).Scan(&total); err != nil {
		return out, err
	}
	out.Seeded = total == 0

	var firstSeen, lastSeen time.Time
	var accounted bool
	err = tx.QueryRow(ctx, `
SELECT first_seen_at, last_seen_at, alert_accounted
FROM user_login_ips WHERE user_id=$1 AND ip=$2`, userID, ip).
		Scan(&firstSeen, &lastSeen, &accounted)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		out.NewIP = true
		firstSeen = now
		if _, err := tx.Exec(ctx, `
INSERT INTO user_login_ips(user_id, ip, first_seen_at, last_seen_at,
  last_surface, login_count)
VALUES($1,$2,$3,$3,$4,1)`, userID, ip, now, surface); err != nil {
			return out, err
		}
		accounted = false
	case err != nil:
		return out, err
	case maxAge > 0 && lastSeen.Before(now.Add(-maxAge)):
		// Seen long ago but aged out: a fresh sighting. Reset
		// the row so first_seen/alert accounting start over;
		// Seeded stays false (the user has history), so this
		// alerts like any other new IP.
		out.NewIP = true
		firstSeen = now
		if _, err := tx.Exec(ctx, `
UPDATE user_login_ips
SET first_seen_at=$3, last_seen_at=$3, last_surface=$4,
    login_count=1, alert_accounted=false, notified_at=NULL
WHERE user_id=$1 AND ip=$2`, userID, ip, now, surface); err != nil {
			return out, err
		}
		accounted = false
	default:
		if _, err := tx.Exec(ctx, `
UPDATE user_login_ips
SET last_seen_at=$3, last_surface=$4, login_count=login_count+1
WHERE user_id=$1 AND ip=$2`, userID, ip, now, surface); err != nil {
			return out, err
		}
	}
	out.FirstSeenAt = firstSeen

	if !accounted {
		switch {
		case out.Seeded || suppress:
			// Settled without an alert; notified_at stays NULL
			// so seeding/suppression never starts the cooldown
			// for a genuine new IP right after.
			if _, err := tx.Exec(ctx, `
UPDATE user_login_ips SET alert_accounted=true
WHERE user_id=$1 AND ip=$2`, userID, ip); err != nil {
				return out, err
			}
		case deferClaim:
			// Leave pending; a later login claims it.
		default:
			var cooling bool
			if err := tx.QueryRow(ctx, `
SELECT EXISTS(SELECT 1 FROM user_login_ips
  WHERE user_id=$1 AND ip<>$2 AND notified_at > $3)`,
				userID, ip, now.Add(-cooldown)).Scan(&cooling); err != nil {
				return out, err
			}
			if !cooling {
				if _, err := tx.Exec(ctx, `
UPDATE user_login_ips SET alert_accounted=true, notified_at=$3
WHERE user_id=$1 AND ip=$2`, userID, ip, now); err != nil {
					return out, err
				}
				out.Notify = true
				out.ClaimedAt = now
			}
			// Cooling: leave pending; a later login claims it.
		}
	}

	// Age prune (other rows; the current row was just touched)
	// and the per-user cap, most-recent wins. A pending row
	// pushed past the cap is dropped with its deferred alert —
	// the bound that keeps IP-rotation floods finite.
	if maxAge > 0 {
		if _, err := tx.Exec(ctx, `
DELETE FROM user_login_ips
WHERE user_id=$1 AND ip<>$2 AND last_seen_at < $3`,
			userID, ip, now.Add(-maxAge)); err != nil {
			return out, err
		}
	}
	if _, err := tx.Exec(ctx, `
DELETE FROM user_login_ips
WHERE user_id=$1 AND ip IN (
  SELECT ip FROM user_login_ips WHERE user_id=$1
  ORDER BY (ip=$2) DESC, last_seen_at DESC, first_seen_at DESC
  OFFSET $3)`, userID, ip, maxPerUser); err != nil {
		return out, err
	}

	if err := tx.Commit(ctx); err != nil {
		return LoginIPOutcome{}, err
	}
	return out, nil
}

// ReleaseLoginIPClaim undoes a Notify claim whose send failed,
// so a later login retries the alert. The notified_at match
// keeps a stale release from clearing a newer claim.
func (s *Store) ReleaseLoginIPClaim(ctx context.Context,
	userID int64, ip string, claimedAt time.Time) error {
	_, err := s.pool.Exec(ctx, `
UPDATE user_login_ips SET alert_accounted=false, notified_at=NULL
WHERE user_id=$1 AND ip=$2 AND notified_at=$3`,
		userID, ip, claimedAt)
	return err
}
