package store

import "context"

// HasObservedThinking uses existing attempt facts, plus request-only legacy
// history. A rejected verification response is never confirmation evidence.
func (s *Store) HasObservedThinking(ctx context.Context, provider, model string) (bool, error) {
	var found bool
	err := s.readDB.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM request_attempts WHERE provider_id=?1 AND upstream_model=?2
		AND COALESCE(error_code,'') <> 'thinking_verification_buffer_limit'
		AND typeof(reasoning_tokens)='integer' AND reasoning_tokens>0
		UNION ALL
		SELECT 1 FROM request_records r WHERE provider_id=?1 AND upstream_model=?2
		AND COALESCE(error_code,'') <> 'thinking_verification_buffer_limit'
		AND typeof(reasoning_tokens)='integer' AND reasoning_tokens>0
		AND NOT EXISTS (SELECT 1 FROM request_attempts a WHERE a.request_id=r.request_id)
	)`, provider, model).Scan(&found)
	return found, err
}
