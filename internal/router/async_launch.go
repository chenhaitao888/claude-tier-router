package router

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
)

// Store only the launch receipt and the parent's enum, never the prompt or report.
// This hook may arrive before SubagentStart. Conflicting receipts poison the call.
func (s *Store) bindAsyncLaunch(session, prompt, agent, role, call, tool, plan string) error {
	_, err := s.db.Exec(`INSERT INTO async_launches(session,call,agent,role,plan,prompt)
 SELECT ?1,?2,?3,?4,?5,?6 FROM cooperation_batch_calls b JOIN records r ON r.id=b.request AND r.session=b.session
 WHERE b.session=?1 AND b.call=?2 AND b.tool=?7 AND r.prompt=?6 AND r.kind='inference'
 AND json_extract(r.payload,'$.request_class')='main' AND json_extract(r.payload,'$.cooperation.role')='coordinator'
 ON CONFLICT(session,call) DO UPDATE SET role='',plan='' WHERE agent<>excluded.agent OR role<>excluded.role OR plan<>excluded.plan OR prompt<>excluded.prompt`,
		session, call, agent, role, plan, prompt, tool)
	if err == nil {
		s.retryReviewerHandback(session, agent)
	}
	return err
}

// Multiple reports may be delivered together. Resolve every sender to one
// successful launch, then require a common root in bindTaskContinuation.
// Never derive a follow-up or an authorization from a group of frames.
func verifiedPeerCalls(tx *sql.Tx, r Record) []string {
	if len(r.HandbackAgents) > maxNotificationCalls {
		return nil
	}
	calls := make([]string, 0, len(r.HandbackAgents))
	for i, agent := range r.HandbackAgents {
		if slices.Contains(r.HandbackAgents[:i], agent) {
			return nil
		}
		var call string
		err := tx.QueryRow(`SELECT MIN(a.call) FROM async_launches a JOIN cooperation_runs c USING(session,agent,prompt)
  JOIN cooperation_batch_calls b ON b.session=a.session AND b.call=a.call AND b.tool IN ('Agent','Task')
  JOIN records p ON p.session=a.session AND p.id=b.request AND p.prompt=a.prompt
  LEFT JOIN cooperation_runs pending ON pending.session=a.session AND pending.agent=a.agent AND pending.prompt=?3
  WHERE a.session=?1 AND a.agent=?2 AND a.prompt<>?3 AND a.role=json_extract(c.payload,'$.role')
  AND json_extract(c.payload,'$.attempts')=1 AND json_extract(c.payload,'$.stop_without_start') IS NULL
  AND json_extract(c.payload,'$.tool_use_id') IS NULL
  AND ((pending.agent IS NULL AND json_extract(c.payload,'$.status') NOT IN ('running','budget_exhausted'))
    OR (json_extract(c.payload,'$.status')='running' AND json_extract(pending.payload,'$.stop_without_start')=1
      AND json_extract(pending.payload,'$.role')=a.role AND json_extract(pending.payload,'$.tool_use_id') IS NULL
      AND julianday(json_extract(c.payload,'$.updated_at'))<=julianday(json_extract(pending.payload,'$.updated_at'))))
  AND json_extract(p.payload,'$.complete')=1 AND json_extract(p.payload,'$.http_status')=200
  AND (SELECT count(*) FROM async_launches WHERE session=a.session AND agent=a.agent)=1
  AND (SELECT count(*) FROM cooperation_runs WHERE session=a.session AND agent=a.agent)=1+(pending.agent IS NOT NULL)
  AND EXISTS(SELECT 1 FROM records w WHERE w.session=a.session AND w.prompt=a.prompt AND w.rowid>p.rowid
    AND w.rowid<(SELECT rowid FROM records WHERE id=?4)
    AND (pending.agent IS NULL OR julianday(w.started)<=julianday(json_extract(pending.payload,'$.updated_at')))
    AND w.kind='inference' AND json_extract(w.payload,'$.agent_id')=a.agent
    AND json_extract(w.payload,'$.request_class')='subagent' AND json_extract(w.payload,'$.cooperation.role')=a.role
    AND json_extract(w.payload,'$.cooperation.worker_attempt')=1 AND json_extract(w.payload,'$.complete')=1
    AND json_extract(w.payload,'$.actual_tier')=CASE a.role WHEN 'executor' THEN 'low' ELSE 'high' END
    AND json_extract(w.payload,'$.http_status')=200)
  HAVING count(*)=1`, r.Session, agent, r.Prompt, r.ID).Scan(&call)
		if err != nil {
			return nil
		}
		calls = append(calls, call)
	}
	return calls
}

// A group can arrive before one or more Stop events. Retry only pending
// groups containing this worker, and require the same evidence as at intake.
func linkPendingPeers(tx *sql.Tx, session, agent string) error {
	rows, err := tx.Query(`SELECT r.id,r.prompt,json_extract(r.payload,'$.handback_agent_ids')
		FROM records r WHERE r.session=? AND r.kind='inference'
		AND json_extract(r.payload,'$.handback_agent_ids') IS NOT NULL
		AND EXISTS (SELECT 1 FROM json_each(r.payload,'$.handback_agent_ids') WHERE value=?)
		AND NOT EXISTS (SELECT 1 FROM task_continuations t WHERE t.session=r.session AND t.prompt=r.prompt)`,
		session, agent)
	if err != nil {
		return err
	}
	defer rows.Close()
	var groups []Record
	for rows.Next() {
		r := Record{Session: session}
		var raw string
		if err := rows.Scan(&r.ID, &r.Prompt, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &r.HandbackAgents); err != nil {
			return err
		}
		groups = append(groups, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range groups {
		calls := verifiedPeerCalls(tx, r)
		if len(calls) == 0 {
			continue
		}
		if err := bindTaskContinuation(tx, r, calls); err != nil {
			return err
		}
		for _, peer := range r.HandbackAgents {
			if _, err := reconcileCandidate(tx, session, peer, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func asyncReportDigest(message string) string {
	digest := sha256.Sum256([]byte(reportJSON(message)))
	return hex.EncodeToString(digest[:])
}

// Stop can land under the original prompt BEFORE the parent wakes. In that
// case there may never be a second Stop under the new frame. Require launch,
// start, a completed worker inference and exactly one first-frame candidate.
// This repairs attribution only. Delivery has independent, stricter checks.
func linkFinishedLaunch(tx *sql.Tx, session, agent string) error {
	var child, owner, root string
	err := tx.QueryRow(`WITH candidates AS (
 SELECT f.prompt child,a.prompt owner,COALESCE(t.root,a.prompt) root
 FROM async_launches a JOIN cooperation_runs c USING(session,agent,prompt)
 JOIN cooperation_batch_calls b ON b.session=a.session AND b.call=a.call AND b.tool IN ('Agent','Task')
 JOIN records parent ON parent.id=b.request AND parent.session=a.session AND parent.prompt=a.prompt
 JOIN records f ON f.session=a.session AND f.kind='inference' AND json_extract(f.payload,'$.reviewer_handback_agent_id')=a.agent
 LEFT JOIN task_continuations t ON t.session=a.session AND t.prompt=a.prompt
 WHERE a.session=?1 AND a.agent=?2 AND a.role=json_extract(c.payload,'$.role')
 AND json_extract(parent.payload,'$.complete')=1 AND json_extract(parent.payload,'$.http_status')=200
 AND json_extract(c.payload,'$.attempts')=1 AND json_extract(c.payload,'$.stop_without_start') IS NULL
 AND json_extract(c.payload,'$.status') NOT IN ('running','budget_exhausted')
 AND json_extract(c.payload,'$.tool_use_id') IS NULL
 AND f.prompt<>a.prompt AND f.prompt<>COALESCE(t.root,a.prompt)
 AND json_extract(f.payload,'$.cooperation.role')='coordinator'
 AND f.rowid=(SELECT MIN(rowid) FROM records WHERE session=?1 AND prompt=f.prompt AND kind='inference'
  AND json_extract(payload,'$.request_class') NOT IN ('auxiliary','compaction'))
 AND NOT EXISTS(SELECT 1 FROM cooperation_runs other WHERE other.session=?1 AND other.agent=?2 AND other.prompt<>a.prompt
  AND (other.prompt<>f.prompt OR json_extract(other.payload,'$.stop_without_start') IS NOT 1
   OR json_extract(other.payload,'$.role')<>a.role OR json_extract(other.payload,'$.status')<>'unstructured'))
 AND NOT EXISTS(SELECT 1 FROM task_continuations WHERE session=?1 AND prompt=f.prompt)
 AND NOT EXISTS(SELECT 1 FROM reviewer_handbacks WHERE session=?1 AND agent=?2 AND owner_prompt<>'')
 AND (SELECT count(*) FROM async_launches WHERE session=?1 AND agent=?2)=1
 AND EXISTS(SELECT 1 FROM records w WHERE w.session=?1 AND w.prompt=a.prompt AND w.rowid<f.rowid AND w.rowid>parent.rowid
  AND w.kind='inference' AND json_extract(w.payload,'$.agent_id')=?2 AND json_extract(w.payload,'$.request_class')='subagent'
  AND json_extract(w.payload,'$.cooperation.worker_attempt')=1 AND json_extract(w.payload,'$.cooperation.role')=a.role
  AND json_extract(w.payload,'$.actual_tier')=CASE a.role WHEN 'executor' THEN 'low' ELSE 'high' END
  AND json_extract(w.payload,'$.http_status')=200 AND json_extract(w.payload,'$.complete')=1))
 SELECT MIN(child),MIN(owner),MIN(root) FROM candidates HAVING count(*)=1`, session, agent).Scan(&child, &owner, &root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM cooperation_runs WHERE session=? AND agent=? AND prompt=? AND json_extract(payload,'$.stop_without_start')=1`, session, agent, child); err != nil {
		return err
	}
	return linkHandbackRoot(tx, session, agent, child, root, owner)
}
