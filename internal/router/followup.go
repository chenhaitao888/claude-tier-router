package router

import (
	"database/sql"
	"encoding/json"
	"log"
	"slices"
	"strings"
	"time"
)

const (
	formatResults = "format_results"
	writeApproved = "write_approved"
)

// Claude supplies the tool and agent IDs in PostToolUse. The continuation plan
// comes from the parent's Agent input. A worker cannot select a tier by putting
// a marker in its returned prose.
type agentReturnEvent struct {
	Tool  string `json:"tool_name"`
	Call  string `json:"tool_use_id"`
	Input struct {
		Prompt     string `json:"prompt"`
		Type       string `json:"subagent_type"`
		Background bool   `json:"run_in_background"`
	} `json:"tool_input"`
	Response json.RawMessage `json:"tool_response"`
}

func (s *Store) bindAgentReturn(session, prompt, parentAgent string, e agentReturnEvent) error {
	if parentAgent != "" || session == "" || prompt == "" || e.Call == "" || len(e.Call) > 200 ||
		(e.Tool != "Agent" && e.Tool != "Task") || len(session) > 200 || len(prompt) > 200 {
		return nil
	}
	role := cooperationRole(e.Input.Type)
	if role != "executor" && role != "reviewer" {
		return nil
	}
	var returned struct {
		Agent  string `json:"agentId"`
		Status string `json:"status"`
		Async  bool   `json:"isAsync"`
	}
	if json.Unmarshal(e.Response, &returned) != nil || returned.Agent == "" || len(returned.Agent) > 200 {
		return nil
	}
	line, _, _ := strings.Cut(strings.TrimSpace(e.Input.Prompt), "\n")
	plan := "judgment"
	switch strings.TrimSpace(line) {
	case "Router-Next: format_results":
		plan = formatResults
	case "Router-Next: write_approved":
		plan = writeApproved
	}
	// Claude can launch asynchronously even when run_in_background is absent.
	if returned.Status == "async_launched" {
		return s.bindAsyncLaunch(session, prompt, returned.Agent, role, e.Call, e.Tool, plan)
	}
	if returned.Status != "completed" || returned.Async || e.Input.Background {
		return nil
	}
	// Only bind a fresh run, once. Unknown/old clients and resumed workers
	// remain eligible for ordinary high-tier coordination.
	_, err := s.db.Exec(`UPDATE cooperation_runs
        SET payload=json_set(payload,'$.tool_use_id',?,'$.on_success',?)
        WHERE session=? AND prompt=? AND agent=? AND json_extract(payload,'$.role')=?
          AND json_extract(payload,'$.attempts')=1 AND json_extract(payload,'$.tool_use_id') IS NULL`,
		e.Call, plan, session, prompt, returned.Agent, role)
	return err
}

// This bit records the worker's structured report, not independent acceptance.
// Missing fields from older agents cannot be interpreted as empty findings.
func reportReadiness(status, message string) (ready, wholeTask bool) {
	if status != "completed" && status != "needs_parent_write" && status != "passed" {
		return false, false
	}
	var report struct {
		WholeTask   bool                             `json:"whole_task_checked"`
		Questions   []string                         `json:"open_questions"`
		Checks      []string                         `json:"checks"`
		Evidence    []string                         `json:"evidence"`
		Conflicts   []string                         `json:"conflicts"`
		Findings    []string                         `json:"findings"`
		Limitations []string                         `json:"limitations"`
		Drafts      []struct{ Path, Content string } `json:"drafts"`
	}
	hasText := func(s string) bool { return strings.TrimSpace(s) != "" }
	if json.Unmarshal([]byte(reportJSON(message)), &report) != nil || !slices.ContainsFunc(report.Checks, hasText) {
		return false, false
	}
	if len(report.Questions)+len(report.Findings)+len(report.Limitations)+len(report.Conflicts) > 0 {
		return false, false
	}
	if status == "passed" {
		clear := report.Findings != nil && report.Limitations != nil
		return clear, clear && report.WholeTask
	}
	if report.Questions == nil {
		return false, false
	}
	if status == "needs_parent_write" {
		return len(report.Drafts) == 1 && strings.TrimSpace(report.Drafts[0].Path) != "" && strings.TrimSpace(report.Drafts[0].Content) != "", false
	}
	return slices.ContainsFunc(report.Evidence, hasText), false
}

// The frame, the reviewer's Stop and its final response normally land within
// seconds of one another. This bounds the routing hint only. Late evidence
// can still establish ownership; the timer never grants a history override.
const pendingHandbackWindow = 5 * time.Minute

func recentHandback(started string) bool {
	at, err := time.Parse(time.RFC3339Nano, started)
	return err == nil && time.Since(at) < pendingHandbackWindow
}

func (s *Store) coordinatorFollowup(req *Request, rec *Record) error {
	// Read the hand-back marker, its verified scope and all workers in one
	// snapshot. The first main record remains authoritative even before Stop.
	const localScope = "SELECT ?2"
	const ownerScope = localScope + ` UNION SELECT h.owner_prompt FROM reviewer_handbacks h JOIN scope ON h.prompt=scope.prompt
		WHERE h.session=?1 AND h.owner_prompt<>''`
	queryWorkers := func(scope string) (*sql.Rows, error) {
		return s.db.Query(`WITH RECURSIVE scope(prompt) AS (`+scope+`),
		frame(frame_row,agent,started,grouped) AS (SELECT rowid,COALESCE(json_extract(payload,'$.reviewer_handback_agent_id'),''),started,
			json_array_length(payload,'$.handback_agent_ids')>1 FROM records
			WHERE session=?1 AND prompt=?2 AND kind='inference' AND
			COALESCE(json_extract(payload,'$.request_class'),'main') NOT IN ('auxiliary','compaction') ORDER BY rowid LIMIT 1),
		possible_roles(role) AS (
			SELECT json_extract(cr.payload,'$.role') FROM frame JOIN cooperation_runs cr
				ON cr.session=?1 AND cr.agent=frame.agent AND cr.prompt<>?2
			WHERE frame.agent<>'' AND json_extract(cr.payload,'$.status')='running'
				AND julianday(json_extract(cr.payload,'$.updated_at'))<=julianday(frame.started)
			UNION
			SELECT json_extract(r.payload,'$.cooperation.role') FROM frame JOIN records r
				ON r.session=?1 AND r.prompt<>?2 AND json_extract(r.payload,'$.agent_id')=frame.agent
			LEFT JOIN cooperation_runs cr ON cr.session=r.session AND cr.prompt=r.prompt AND cr.agent=frame.agent
			WHERE frame.agent<>'' AND r.kind='inference' AND r.rowid<frame.frame_row
				AND json_extract(r.payload,'$.cooperation.role') IN ('executor','reviewer')
				AND json_extract(r.payload,'$.actual_tier') IN ('high','low')
				AND (cr.agent IS NULL OR (json_extract(cr.payload,'$.status')='running'
					AND json_extract(cr.payload,'$.role')=json_extract(r.payload,'$.cooperation.role')
					AND (json_extract(cr.payload,'$.attempts')=1 OR julianday(r.started)>=julianday(json_extract(cr.payload,'$.updated_at')))))
		), state(frame_agent,frame_at,frame_reviewer,verified,grouped) AS (SELECT
			COALESCE((SELECT agent FROM frame),''),COALESCE((SELECT started FROM frame),''),
			(SELECT COUNT(*)=1 AND COALESCE(MIN(role),'')='reviewer' FROM possible_roles),
			EXISTS(SELECT 1 FROM scope WHERE prompt<>?2),COALESCE((SELECT grouped FROM frame),0)),
		sources(prompt,agent,dispatched) AS (
			SELECT prompt,agent,0 FROM cooperation_runs WHERE session=?1 AND prompt IN scope
			UNION ALL SELECT prompt,json_extract(payload,'$.agent_id'),json_extract(payload,'$.actual_tier') IN ('high','low')
			FROM records WHERE session=?1 AND prompt IN scope AND kind='inference'
			AND json_extract(payload,'$.cooperation.role') IN ('executor','reviewer')
		), workers AS (SELECT prompt,agent,MAX(dispatched) dispatched FROM sources GROUP BY prompt,agent)
		SELECT state.frame_agent,state.frame_at,state.frame_reviewer,state.verified,state.grouped,workers.agent,COALESCE(workers.dispatched,0),r.payload FROM state LEFT JOIN workers ON 1
		LEFT JOIN cooperation_runs r ON r.session=?1 AND r.prompt=workers.prompt AND r.agent=workers.agent
		ORDER BY workers.prompt,workers.agent`, rec.Session, rec.Prompt)
	}
	rows, err := queryWorkers(ownerScope)
	if err != nil {
		// Optional attribution can be unavailable while the main ledger is healthy.
		log.Printf("reviewer hand-back scope unavailable: %v", err)
		rows, err = queryWorkers(localScope)
		if err != nil {
			return err
		}
	}
	defer rows.Close()
	byCall := make(map[string]CooperationRun)
	var waitForFrame, frameStopExpired bool
	var hold, issue string
	var lastIssue time.Time
	for rows.Next() {
		var raw, agent sql.NullString
		var frameAgent, frameAt string
		var frameReviewer, verified, grouped, dispatched bool
		if err = rows.Scan(&frameAgent, &frameAt, &frameReviewer, &verified, &grouped, &agent, &dispatched, &raw); err != nil {
			return err
		}
		if frameAgent != "" || verified || grouped {
			req.ProtectHandbackHistory = true
		}
		// Only an unambiguous reviewer role enables the time-limited routing hint.
		waitForFrame = frameAgent != "" && !verified && frameReviewer && recentHandback(frameAt)
		if !agent.Valid {
			continue
		}
		if !raw.Valid {
			req.CooperationDelegated = true
			hold = "missing_report"
			continue
		}
		var run CooperationRun
		if err = json.Unmarshal([]byte(raw.String), &run); err != nil {
			return err
		}
		if run.StopWithoutStart && run.ToolUseID == "" && !dispatched {
			req.ProtectHandbackHistory = true
			// The first frame is always coordinated. Only reviewer evidence
			// extends that recommendation to later turns while ownership is pending.
			if run.Role != "reviewer" {
				continue
			}
			// Count the waiting period from the first piece of evidence. An
			// unmatched Stop must not become a normal worker when it expires.
			sameFrame := run.Prompt == rec.Prompt && run.Agent == frameAgent
			if time.Since(run.Updated) >= pendingHandbackWindow {
				frameStopExpired = frameStopExpired || sameFrame
				continue
			}
			if sameFrame && !recentHandback(frameAt) {
				continue
			}
			req.PendingHandback = true
		}
		req.CooperationDelegated = true
		var problem string
		switch {
		case run.Status == "running":
			hold = "running"
		case !run.DeliveryReady:
			problem = run.Status
			if problem == "completed" || problem == "needs_parent_write" || problem == "passed" {
				problem = "unresolved_report"
			}
		case run.ToolUseID == "":
			hold = "unconfirmed_step"
		}
		if problem != "" && run.Updated.After(lastIssue) {
			lastIssue, issue = run.Updated, problem
		}

		if run.ToolUseID != "" {
			if _, duplicate := byCall[run.ToolUseID]; duplicate {
				hold = "unconfirmed_step"
				byCall[run.ToolUseID] = CooperationRun{} // ambiguous receipt
				continue
			}
			byCall[run.ToolUseID] = run
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	req.PendingHandback = req.PendingHandback || (waitForFrame && !frameStopExpired)
	rec.Cooperation.DelegationObserved = &req.CooperationDelegated
	if !req.CooperationDelegated {
		return nil
	}
	// A local worker changes this turn's policy only when its foreground
	// receipt matches a complete Agent/Task result in the current round.
	tools := req.returnedTools(len(req.Messages) - 1)
	for id, tool := range tools {
		run := byCall[id]
		if (tool != "Agent" && tool != "Task") || run.ToolUseID == "" || run.Status == "running" {
			continue
		}
		if run.Role == "executor" {
			req.ExecutorReturned = true
		}
		if run.Prompt == rec.Prompt && !run.StopWithoutStart {
			req.LocalWorkerReturned = true
		}
	}
	switch {
	case req.ToolFailureCount() > 0:
		hold = "tool_error"
	case req.ComplexContent:
		hold = "content_capability"
	case hold == "":
		var reviewedAt time.Time
		hold, reviewedAt = req.nextDelivery(byCall, tools)
		if issue != "" && !reviewedAt.After(lastIssue) {
			hold = issue
		}
	}
	req.CooperationFollowup = hold
	rec.Cooperation.Followup = hold
	return nil
}

type deliveryBlock struct {
	Type     string
	Name     string
	ID       string
	ResultID string `json:"tool_use_id"`
	Error    bool   `json:"is_error"`
	Text     string
}

// Only a contiguous, successful tool round qualifies. New user instructions,
// unrelated tools, partial replies and compacted history require a fresh decision.
func (r Request) returnedTools(end int) map[string]string {
	return r.toolRound(end, false)
}

// The write checkpoint itself produces tool errors. Only its locally
// verified denials can be treated as handoffs. Receipts still require success.
func (r Request) toolRound(end int, includeErrors bool) map[string]string {
	if end < 1 || r.Messages[end].Role != "user" || r.Messages[end-1].Role != "assistant" {
		return nil
	}
	var calls, results []deliveryBlock
	if json.Unmarshal(r.Messages[end-1].Content, &calls) != nil || json.Unmarshal(r.Messages[end].Content, &results) != nil {
		return nil
	}
	tools := map[string]string{}
	for _, call := range calls {
		if call.Type == "tool_use" {
			if call.ID == "" || call.Name == "" || tools[call.ID] != "" {
				return nil
			}
			tools[call.ID] = call.Name
		}
	}
	received := map[string]bool{}
	for _, result := range results {
		if result.Type == "text" {
			if t, _ := taskText(result.Text); t == "" {
				continue
			}
		}
		if result.Type != "tool_result" || (result.Error && !includeErrors) || tools[result.ResultID] == "" || received[result.ResultID] {
			return nil
		}
		received[result.ResultID] = true
	}
	if len(tools) == 0 || len(received) != len(tools) {
		return nil
	}
	return tools
}

func (r Request) nextDelivery(runs map[string]CooperationRun, tools map[string]string) (string, time.Time) {
	var reviewedAt time.Time
	if len(tools) == 0 {
		return "unconfirmed_step", time.Time{}
	}
	// After a single successful Write for an approved draft, only reporting
	// that result remains. Do not carry the cheap recommendation to other tools.
	wrote := false
	if len(tools) == 1 {
		for _, name := range tools {
			wrote = name == "Write"
		}
	}
	if wrote {
		tools = r.returnedTools(len(r.Messages) - 3)
		if len(tools) == 0 {
			return "unconfirmed_step", time.Time{}
		}
	}
	plan := ""
	for id, name := range tools {
		run, found := runs[id]
		if !found || (name != "Agent" && name != "Task") {
			return "unconfirmed_step", time.Time{}
		}
		switch run.OnSuccess {
		case formatResults:
			if wrote || (run.Status != "completed" && run.Status != "passed") {
				return "unexpected_result", time.Time{}
			}
		case writeApproved:
			if len(tools) != 1 || (run.Status != "needs_parent_write" && run.Status != "passed") {
				return "unexpected_result", time.Time{}
			}
		default:
			return "judgment", time.Time{}
		}

		if run.Status == "passed" && run.WholeTaskChecked && run.Started.After(reviewedAt) {
			reviewedAt = run.Started
		}
		plan = run.OnSuccess
	}
	if wrote {
		return formatResults, reviewedAt
	}
	return plan, reviewedAt
}
