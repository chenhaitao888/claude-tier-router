package router

import "time"

// These hints are advisory. A denial could itself trigger repeated model turns.
// Deduplicate by the originating request, including parallel calls.
func (s *Store) pollHint(e batchEvent, r Record, root string) (string, bool, error) {
	res, err := s.db.Exec(`UPDATE execution_calls SET signal='poll' WHERE request=? AND call=? AND tool='ListAgents' AND signal=''
 AND NOT EXISTS(SELECT 1 FROM execution_calls WHERE request=? AND signal='poll')`, r.ID, e.Call, r.ID)
	if err != nil {
		return "", false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return "", false, err
	}
	var recent bool
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM execution_calls c JOIN records r ON r.id=c.request
		LEFT JOIN task_continuations t ON t.session=r.session AND t.prompt=r.prompt
		WHERE c.session=?1 AND c.agent='' AND c.signal='poll' AND COALESCE(t.root,r.prompt)=?2
		AND r.rowid<(SELECT rowid FROM records WHERE id=?3)
		AND julianday(r.started) BETWEEN julianday(?4)-1.0/1440 AND julianday(?4))`,
		r.Session, root, r.ID, r.Started.UTC().Format(time.RFC3339Nano)).Scan(&recent)
	if err != nil || !recent {
		return "", false, err
	}
	return "Repeated ListAgents within a minute. Wait for the worker notification or do independent work. Do not poll again immediately or relaunch pending work.", false, nil
}

func contextStage(r Record) string {
	b := r.Decision.ContextBudget
	if b == nil {
		return ""
	}
	limit := b.limit(r.Actual)
	if limit <= 0 || float64(b.EstimatedTotal) < 0.70*float64(limit) {
		return ""
	}
	if float64(b.EstimatedTotal) >= 0.90*float64(limit) {
		return "context_90"
	}
	return "context_70"
}

func (s *Store) contextHint(e batchEvent, r Record, root string) (string, bool, error) {
	stage := contextStage(r)
	if stage == "" {
		return "", false, nil
	}
	res, err := s.db.Exec(`INSERT INTO execution_signals(session,prompt,stage,request,call,action)
 VALUES(?,?,?,?,?,'suggest') ON CONFLICT DO NOTHING`, r.Session, root, stage, r.ID, e.Call)
	if err != nil {
		return "", false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return "", false, err
	}
	return "Long context. At the next safe checkpoint consolidate scope, changed paths, verified results, open issues and outstanding workers. Keep subsequent tool output short. Avoid repeating completed checks unless the inputs change or review requires it.", false, nil
}
