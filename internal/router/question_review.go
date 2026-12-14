package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
)

const QuestionReviewHookPath = "/api/cooperation/question-review"

// Keep the hook matcher and the set of tool names bound from replies aligned.
const QuestionReviewToolMatcher = `^(Read|Grep|Glob|Bash|mcp__.+)$`

type QuestionReview struct {
	Tier         string  `json:"recommended,omitempty"`
	Reason       string  `json:"reason"`
	Confidence   float64 `json:"confidence"`
	Hinted       bool    `json:"hinted,omitempty"`
	StopNudge    bool    `json:"stop_nudge,omitempty"`
	HighParent   bool    `json:"high_parent,omitempty"`
	HistoryMedia bool    `json:"historical_media,omitempty"`
}

func (c Config) lockedReviewEnabled() bool {
	return c.Mode == "auto" && c.Classifier.Enabled && !c.Cooperation.DisableLockedQuestionReview
}

func (q *QuestionReview) needsReviewer() bool {
	return q != nil && q.Tier == "high" && q.Reason == "classifier_complex"
}

var questionReviewTool = regexp.MustCompile(QuestionReviewToolMatcher).MatchString

// The first main request records which parent the assessment was for. An
// execution suggestion for Opus must never become a Flash review directive.
const questionReviewRows = `SELECT q.session,q.prompt,q.tier,q.reason,q.confidence,q.hinted,q.stop_nudge,
	json_extract(r.payload,'$.cooperation.text_assessment') IS NOT NULL,
	COALESCE(json_extract(r.payload,'$.cooperation.historical_media'),0)
	FROM question_reviews q LEFT JOIN records r ON r.rowid=(SELECT rowid FROM records
	  WHERE session=q.session AND prompt=q.prompt AND kind='inference'
	  AND json_extract(payload,'$.request_class')='main' AND COALESCE(json_extract(payload,'$.agent_id'),'')=''
	  ORDER BY rowid LIMIT 1)`

func (s *Store) questionReview(session, prompt string) (*QuestionReview, error) {
	var q QuestionReview
	var key taskKey
	err := s.db.QueryRow(questionReviewRows+` WHERE q.session=?1 AND q.prompt=`+resolvedPromptSQL, session, prompt).
		Scan(&key.Session, &key.Prompt, &q.Tier, &q.Reason, &q.Confidence, &q.Hinted, &q.StopNudge, &q.HighParent, &q.HistoryMedia)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &q, err
}

// Reserve one classifier attempt for a newly seen human turn. The main
// request is already in the ledger. A continuation or known prompt cannot
// claim another assessment, even if its latest payload contains user text.
func (s *Store) reserveQuestionReview(r Record) (bool, error) {
	result, err := s.db.Exec(`INSERT INTO question_reviews(session,prompt)
		SELECT ?1,?2 WHERE NOT EXISTS (SELECT 1 FROM task_continuations WHERE session=?1 AND prompt=?2)
		AND ?3=(SELECT id FROM records WHERE session=?1 AND prompt=?2 AND kind='inference'
			AND COALESCE(json_extract(payload,'$.request_class'),'main') IN ('main','')
			AND COALESCE(json_extract(payload,'$.agent_id'),'')='' ORDER BY rowid LIMIT 1)
		ON CONFLICT(session,prompt) DO NOTHING`, r.Session, r.Prompt, r.ID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (g *Gateway) reassessLockedQuestion(ctx context.Context, req Request, rec Record, highParent bool) (*QuestionReview, bool) {
	prior, err := g.Store.questionReview(rec.Session, rec.Prompt)
	if err != nil {
		g.logError("could not read locked-question assessment")
		return nil, false
	}
	if prior != nil || req.CurrentNonText ||
		!isNewQuestionText(req.CurrentUserText) || len(req.ContinuationCalls) != 0 {
		return prior, false
	}
	reserved, err := g.Store.reserveQuestionReview(rec)
	if err != nil {
		g.logError("could not reserve locked-question assessment")
		return nil, false
	}
	if !reserved {
		return nil, false
	}
	req.Text = req.CurrentUserText
	if highParent {
		// An Opus parent can have images, thinking and old tool failures.
		// Evaluate just the new text. Never forward those blocks to Flash.
		req = Request{Text: req.CurrentUserText}
	}
	tier, reason, confidence := g.classify(ctx, rec, req)
	if _, err := g.Store.db.Exec(`UPDATE question_reviews SET tier=?,reason=?,confidence=?
		WHERE session=? AND prompt=?`, tier, reason, confidence, rec.Session, rec.Prompt); err != nil {
		g.logError("could not save locked-question assessment")
	}
	return &QuestionReview{Tier: tier, Reason: reason, Confidence: confidence, HighParent: highParent}, true
}

// Preserve the high parent, including any earlier media. Only a fresh
// text-only question can be offered to a new, isolated execution worker.
func (g *Gateway) assessHighParent(ctx context.Context, req Request, rec *Record) *QuestionReview {
	if !g.Config.lockedReviewEnabled() || !req.HasHistory ||
		(!req.Protected && !req.ComplexContent && g.Config.Policy.AllowTextSwitch) ||
		req.CooperationDelegated || req.PendingHandback || req.ReviewerHandback != "" ||
		req.ProtectHandbackHistory || len(req.ContinuationCalls) != 0 {
		return nil
	}
	q, fresh := g.reassessLockedQuestion(ctx, req, *rec, true)
	if q == nil || !q.HighParent {
		return nil
	}
	rec.Cooperation.TextAssessment = q.Reason
	rec.Cooperation.HistoricalMedia = q.HistoryMedia || (fresh && req.ComplexContent)
	rec.Cooperation.LookupEligible = q.Tier == "low" && q.Confidence >= lookupConfidence && factualFollowup(req.Text)
	if !fresh {
		return nil
	}
	return q
}

func isNewQuestionText(text string) bool {
	if text == "" || strings.HasPrefix(text, "[Your previous response had no visible output") {
		return false
	}
	for _, prefix := range []string{backgroundNotificationMarker, "Another Claude session sent a message:", "Stop hook feedback:", "<local-command", "<command-", "<task-notification", "This session is being continued"} {
		if strings.HasPrefix(text, prefix) {
			return false
		}
	}
	return true
}

type questionReviewEvent struct {
	Session    string `json:"session_id"`
	Prompt     string `json:"prompt_id"`
	Agent      string `json:"agent_id"`
	AgentType  string `json:"agent_type"`
	Event      string `json:"hook_event_name"`
	Tool       string `json:"tool_name"`
	Call       string `json:"tool_use_id"`
	StopActive bool   `json:"stop_hook_active"`
}

const questionReviewHint = "Router assessed this new question as requiring high-tier judgment. Keep the current conversation on its existing model. If delegation is permitted, use one foreground Agent call to router-reviewer with the original question, technical evidence, uncertainties and acceptance checks. Gather any missing read-only evidence first. Use the review to answer the user, and report any blocker honestly."

func (g *Gateway) questionReviewHook(w http.ResponseWriter, r *http.Request) {
	var e questionReviewEvent
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	if decoder.Decode(&e) != nil || decoder.Decode(new(any)) != io.EOF {
		errorJSON(w, 400, "invalid question review hook")
		return
	}
	reply := map[string]any{}
	if !g.Config.lockedReviewEnabled() ||
		e.Session == "" || e.Agent != "" || e.AgentType != "" ||
		len(e.Session) > 200 || len(e.Prompt) > 200 || len(e.Call) > 200 || len(e.Tool) > 200 {
		jsonResponse(w, reply)
		return
	}
	isTool := e.Event == "PreToolUse" && e.Call != "" && questionReviewTool(e.Tool)
	isStop := e.Event == "Stop" && !e.StopActive && e.Prompt != ""
	if isTool || isStop {
		nudge, err := g.Store.claimQuestionReviewNudge(e, isStop)
		if err != nil {
			g.logError("could not record locked-question review prompt")
		} else if nudge {
			if isStop {
				reply["decision"] = "block"
				reply["reason"] = questionReviewHint
			} else {
				reply["hookSpecificOutput"] = map[string]string{
					"hookEventName": "PreToolUse", "additionalContext": questionReviewHint,
				}
			}
		}
	}
	jsonResponse(w, reply)
}

// Check the precise originating request and atomically consume each one-time
// signal. Never infer a Stop hook's prompt from the most recent session row.
func (s *Store) claimQuestionReviewNudge(e questionReviewEvent, stop bool) (bool, error) {
	column := "hinted"
	args := []any{e.Session, e.Prompt, e.Call, e.Tool}
	request := `SELECT r.root_prompt FROM cooperation_batch_calls c
		JOIN task_record_roots r ON r.id=c.request AND r.session=c.session
		WHERE c.session=?1 AND c.call=?3 AND c.tool=?4 AND (?2='' OR r.prompt=?2)
		AND json_extract(r.payload,'$.cooperation.role')='coordinator'
		AND json_extract(r.payload,'$.actual_tier')='low'
		AND json_extract(r.payload,'$.cooperation.locked_review_eligible')=1`
	if stop {
		column = "stop_nudge"
		args = args[:2]
		request = `SELECT root_prompt FROM (
			SELECT r.root_prompt,r.payload FROM task_record_roots r
			WHERE r.session=?1 AND r.prompt=?2 AND r.kind='inference'
			AND json_extract(r.payload,'$.request_class')='main' AND json_extract(r.payload,'$.agent_id')=''
			ORDER BY r.started DESC,r.id DESC LIMIT 1
		) WHERE json_extract(payload,'$.actual_tier')='low'
		  AND json_extract(payload,'$.cooperation.locked_review_eligible')=1`
	}
	eligible := ` WHERE q.session=?1 AND q.prompt=(` + request + `)
		AND q.tier='high' AND q.reason='classifier_complex' AND q.` + column + `=0
		AND NOT EXISTS (SELECT 1 FROM cooperation_runs cr
			LEFT JOIN task_continuations a ON a.session=cr.session AND a.prompt=cr.prompt
			WHERE cr.session=q.session AND COALESCE(a.root,cr.prompt)=q.prompt
			AND json_extract(cr.payload,'$.role')='reviewer')
		AND NOT EXISTS (SELECT 1 FROM task_record_roots r WHERE r.session=q.session AND r.root_prompt=q.prompt
			AND r.kind='inference' AND json_extract(r.payload,'$.cooperation.role')='reviewer'
			AND json_extract(r.payload,'$.actual_tier')='high')`
	// Most tool hooks have no review to prompt. Give those hooks a read-only
	// path, then repeat the conditions atomically if consuming a signal.
	var eligibleNow bool
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM question_reviews q"+eligible+")", args...).Scan(&eligibleNow); err != nil || !eligibleNow {
		return false, err
	}
	result, err := s.db.Exec("UPDATE question_reviews AS q SET "+column+"=1"+eligible, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s *Store) addQuestionReviews(groups map[taskKey]*TaskSummary) error {
	rows, err := s.read.Query(questionReviewRows)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key taskKey
		var q QuestionReview
		if err := rows.Scan(&key.Session, &key.Prompt, &q.Tier, &q.Reason, &q.Confidence, &q.Hinted, &q.StopNudge, &q.HighParent, &q.HistoryMedia); err != nil {
			return err
		}
		if task := groups[key]; task != nil {
			task.QuestionReview = &q
		}
	}
	return rows.Err()
}
