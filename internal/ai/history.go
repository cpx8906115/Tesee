package ai

// Persistent per-user chat history (schema v41). Reopening /ai
// restores the conversation; "新对话" clears it. Capped so the
// table cannot grow unbounded.

import "context"

const (
	maxStoredHistory = 200 // rows kept per user
	historyLoadLimit = 100 // rows returned to the UI
)

// History returns the user's stored turns, oldest first.
func (s *Service) History(ctx context.Context, userID int64) ([]Message, error) {
	rows, err := s.store.Pool().Query(ctx, `
SELECT role, content FROM (
  SELECT id, role, content FROM ai_chat_history
  WHERE user_id=$1 ORDER BY id DESC LIMIT $2
) t ORDER BY id`, userID, historyLoadLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.Role, &m.Content); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// appendHistory stores one user+assistant exchange and prunes
// beyond maxStoredHistory. Best-effort: a history write failure
// must not fail the chat reply itself.
func (s *Service) appendHistory(ctx context.Context, userID int64, user, assistant string) {
	if userID == 0 || user == "" {
		return
	}
	pool := s.store.Pool()
	if _, err := pool.Exec(ctx,
		`INSERT INTO ai_chat_history(user_id, role, content) VALUES($1,'user',$2),($1,'assistant',$3)`,
		userID, user, assistant); err != nil {
		return
	}
	_, _ = pool.Exec(ctx, `
DELETE FROM ai_chat_history WHERE user_id=$1 AND id NOT IN (
  SELECT id FROM ai_chat_history WHERE user_id=$1 ORDER BY id DESC LIMIT $2)`,
		userID, maxStoredHistory)
}

// ClearHistory deletes the user's stored conversation.
func (s *Service) ClearHistory(ctx context.Context, userID int64) error {
	_, err := s.store.Pool().Exec(ctx,
		`DELETE FROM ai_chat_history WHERE user_id=$1`, userID)
	return err
}
