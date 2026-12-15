package router

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const ExecutionHookPath = "/api/cooperation/execution"

func (s *Store) addExecutionSignals(groups map[taskKey]*TaskSummary, aliases taskContinuations) error {
	rows, err := s.read.Query("SELECT session,prompt,stage,action FROM execution_signals ORDER BY rowid")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key taskKey
		var stage, action string
		if err := rows.Scan(&key.Session, &key.Prompt, &stage, &action); err != nil {
			return err
		}
		if task := groups[aliases.root(key)]; task != nil {
			task.ExecutionSignals = append(task.ExecutionSignals, stage+"_"+action)
		}
	}
	return rows.Err()
}

const planHint = "Reassess this goal independently of past worker failures. Before the next batch, check whether the scope and checks are settled. If so and permitted, use one fresh foreground router-executor for a small text-only task. Give exact files, changes and checks. Extract any necessary facts from old screenshots yourself. Keep diagnosis, acceptance and publishing in the parent. Delegate a settled change and its checks together. For read-only reviews, give a worker the mechanical evidence collection, including source-line checks, counts and table lookups."
const lookupHint = "This factual follow-up needs retrieval. If permitted, use one foreground router-executor even for a single lookup. Supply the referents from the previous answer and the exact source and fields. Ask for evidence, not new judgments. If unavailable or blocked, proceed within existing permissions."
const evidenceHint = "Gather the remaining read-only evidence in one bounded foreground router-executor task when permitted. Give paths, line references, counts and checks. Retain the assessment and final verification in the parent. If the source or scope is still unclear, clarify it and continue within the original permissions."
const recoveryHint = "An earlier worker reached its limit or failed. Check partial results first. For independent work, reassess delegation now. If permitted, hand only one smaller missing unit to a fresh foreground router-executor. Do not repeat completed actions. If the same unit fails again, take over or report the blocker."
const writeHint = "Execution checkpoint. If authorized, call a foreground router-executor now for these edits and the targeted checks. Give exact paths, changes and the build or test command. A small patch is still suitable for delegation. Keep diagnosis, acceptance and publishing in the parent. If delegation is forbidden, unavailable or blocked, explain why and proceed within the original permissions."
const retryHint = "These writes repeat a paused change. Use Agent with router-executor for the exact edits and targeted checks before continuing. Verify its result. If delegation is unavailable, forbidden or blocked, explain the constraint and proceed within the original permissions. Do not switch tools to bypass the checkpoint."

func workerWarning(c *CooperationTrace) string {
	used, limit := c.ExecutorRequests, c.ExecutorLimit
	if limit < 2 || used >= limit {
		return ""
	}
	switch {
	case used == limit-1 || used == (limit*9+9)/10:
		return "finish"
	case used == (limit*7+9)/10:
		return "checkpoint"
	}
	return ""
}

func (g *Gateway) trackExecutionCall(r Record, tool string) bool {
	switch r.Cooperation.Role {
	case "executor":
		return r.Class == "subagent" && (tool == "SubagentHandback" || workerWarning(r.Cooperation) != "")
	case "coordinator":
		if g.Config.Cooperation.CheckpointMode() == "off" {
			return false
		}
		// Neither status checks nor context reminders require delegation.
		if tool == "ListAgents" || contextStage(r) != "" {
			return true
		}
		if tool == "Bash" && len(r.Decision.Reasons) > 0 && r.Decision.Reasons[0] == stepCheck {
			return true
		}
		if r.Cooperation.AgentToolAvailable == nil || !*r.Cooperation.AgentToolAvailable || r.Cooperation.Stage == "delivery" {
			return false
		}
		if tool == "Edit" || tool == "Write" {
			return r.Actual == "high" || r.Cooperation.Stage == "direct"
		}
		return r.Actual == "high" && (tool == "ToolSearch" || tool == "ExitPlanMode" || questionReviewTool(tool))
	}
	return false
}

// Call IDs can repeat across parallel workers. Never use the last session
// request as a substitute for the actual tool's originating model reply.
func (s *Store) bindExecutionCall(r Record, call, tool string) error {
	if call == "" || len(call) > 200 || len(tool) > 200 {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO execution_calls(session,agent,call,tool,request) VALUES(?,?,?,?,?)
		ON CONFLICT(session,agent,call,tool) DO UPDATE SET request='' WHERE request<>excluded.request`,
		r.Session, r.Agent, call, tool, r.ID)
	return err
}

func (g *Gateway) executionHook(w http.ResponseWriter, r *http.Request) {
	var e batchEvent
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	if d.Decode(&e) != nil || d.Decode(new(any)) != io.EOF {
		errorJSON(w, 400, "invalid execution event")
		return
	}
	reply := map[string]any{}
	pre := e.Event == "PreToolUse" && e.Tool != "SubagentHandback"
	post := e.Event == "PostToolUse" && e.Tool == "SubagentHandback" && e.Agent != ""
	if g.Config.Mode != "auto" || (!pre && !post) || e.Session == "" || e.Call == "" ||
		len(e.Session) > 200 || len(e.Prompt) > 200 || len(e.Call) > 200 || len(e.Agent) > 200 || len(e.Tool) > 200 {
		jsonResponse(w, reply)
		return
	}
	hint, pause, err := g.Store.executionSignal(e, g.Config.Cooperation)
	if err != nil {
		g.logError("execution checkpoint unavailable")
	} else if hint != "" {
		output := map[string]string{"hookEventName": "PreToolUse"}
		if pause {
			output["permissionDecision"] = "deny"
			output["permissionDecisionReason"] = hint
		} else {
			output["additionalContext"] = hint
		}
		reply["hookSpecificOutput"] = output
	}
	jsonResponse(w, reply)
}

func (s *Store) executionSignal(e batchEvent, config CooperationConfig) (string, bool, error) {
	var root, raw string
	err := s.db.QueryRow(`SELECT r.root_prompt,r.payload FROM execution_calls c
		JOIN task_record_roots r ON r.id=c.request AND r.session=c.session
		WHERE c.session=? AND c.agent=? AND c.call=? AND c.tool=?`, e.Session, e.Agent, e.Call, e.Tool).Scan(&root, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var r Record
	if err = json.Unmarshal([]byte(raw), &r); err != nil {
		return "", false, err
	}
	if r.Cooperation == nil || r.Agent != e.Agent || r.Session != e.Session || root == "" {
		return "", false, nil
	}
	// A parallel notification can change the hook prompt while the worker
	// continues. Only an advisory budget hint may ignore the current prompt.
	// The exact tool binding above and the worker's live attempt are mandatory.
	if r.Cooperation.Role == "executor" && r.Actual == "low" && e.Tool != "SubagentHandback" {
		if r.Cooperation.WorkerAttempt == 0 && e.Prompt != "" && e.Prompt != r.Prompt {
			return "", false, nil
		}
		hint, err := s.workerHint(e, r)
		return hint, false, err
	}
	if e.Prompt != "" && e.Prompt != r.Prompt {
		if e.Tool != "SubagentHandback" {
			return "", false, nil
		}
		owner, err := s.existingTaskPrompt(e.Session, e.Prompt)
		if err != nil || owner != root {
			return "", false, nil
		}
	}
	if r.Cooperation.Role == "executor" && r.Actual == "low" && e.Tool == "SubagentHandback" {
		return "", false, s.recordExecutorReport(e, r)
	}
	if config.CheckpointMode() == "off" || r.Cooperation.Role != "coordinator" {
		return "", false, nil
	}
	if e.Tool == "ListAgents" {
		return s.pollHint(e, r, root)
	}
	if r.Cooperation.AgentToolAvailable == nil || !*r.Cooperation.AgentToolAvailable ||
		r.Cooperation.Stage == "delivery" || e.Tool == "Monitor" {
		return s.contextHint(e, r, root)
	}
	if r.Actual == "low" {
		// A direct Flash edit still needs a check and subsequent review.
		// Only high-tier writes can trigger a delegation pause.
		if r.Cooperation.Stage == "direct" && (e.Tool == "Edit" || e.Tool == "Write") {
			if err := s.markDirectWrite(r.ID, e); err != nil {
				return "", false, err
			}
		}
		return s.contextHint(e, r, root)
	}
	hint, pause, err := s.coordinatorCheckpoint(e, r, root, config)
	if hint != "" || pause || err != nil {
		return hint, pause, err
	}
	return s.contextHint(e, r, root)
}

func (s *Store) markDirectWrite(request string, e batchEvent) error {
	_, err := s.db.Exec("UPDATE execution_calls SET signal='direct' WHERE request=? AND call=? AND tool=? AND signal=''", request, e.Call, e.Tool)
	return err
}

func (s *Store) workerHint(e batchEvent, r Record) (string, error) {
	level := workerWarning(r.Cooperation)
	if level == "" {
		return "", nil
	}
	// Verify the live attempt and consume the hint in one write so a delayed
	// hook cannot deliver an old reminder after Stop or a new Start.
	res, err := s.db.Exec(`UPDATE execution_calls SET signal=?1 WHERE request=?2 AND call=?3 AND tool=?4
		AND NOT EXISTS(SELECT 1 FROM execution_calls WHERE request=?2 AND signal<>'')
		AND (?5=0 OR EXISTS(SELECT 1 FROM cooperation_runs WHERE session=?6 AND prompt=?7 AND agent=?8
			AND json_extract(payload,'$.role')='executor' AND json_extract(payload,'$.status')='running'
			AND json_extract(payload,'$.attempts')=?5))`,
		level, r.ID, e.Call, e.Tool, r.Cooperation.WorkerAttempt, r.Session, r.Prompt, r.Agent)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return "", err
	}
	remaining := r.Cooperation.ExecutorLimit - r.Cooperation.ExecutorRequests
	action := "Save partial progress now, finish a targeted check and reserve a request for your structured report."
	if level == "finish" {
		action = "Return your structured report next. Do not start more work. Include completed changes, evidence and remaining steps. Use blocked or needs_design for incomplete work."
	}
	return fmt.Sprintf("Router executor budget: %d of %d model requests remaining. %s", remaining, r.Cooperation.ExecutorLimit, action), nil
}

func (s *Store) coordinatorCheckpoint(e batchEvent, r Record, root string, config CooperationConfig) (string, bool, error) {
	// Recovery belongs to an individual question. A failure may justify
	// replanning that item, never disabling delegation for later questions.
	var failed, active bool
	err := s.db.QueryRow(`SELECT
		EXISTS(SELECT 1 FROM task_record_roots r WHERE r.session=?1 AND r.root_prompt=?2
			AND json_extract(r.payload,'$.error')='cooperation_executor_budget')
		OR EXISTS(SELECT 1 FROM cooperation_batch_calls b JOIN task_record_roots r ON r.id=b.request
			WHERE b.session=?1 AND r.root_prompt=?2 AND b.outcome='executor_failed'),
		EXISTS(SELECT 1 FROM cooperation_runs c LEFT JOIN task_continuations a ON a.session=c.session AND a.prompt=c.prompt
			WHERE c.session=?1 AND COALESCE(a.root,c.prompt)=?2 AND json_extract(c.payload,'$.status')='running')`, e.Session, root).Scan(&failed, &active)
	if err != nil {
		return "", false, err
	}
	stage, hint := "plan", planHint
	switch {
	case failed || r.Cooperation.Followup == "blocked" || r.Cooperation.Followup == "budget_exhausted":
		stage, hint = "recovery", recoveryHint
	case active || r.Cooperation.Followup != "":
		return "", false, nil
	case e.Tool == "Edit" || e.Tool == "Write":
		if config.CheckpointMode() == "handoff" {
			return s.writeCheckpoint(e, r, root)
		}
		stage, hint = "write", writeHint
		if err := s.markDirectWrite(r.ID, e); err != nil {
			return "", false, err
		}
	case e.Tool == "ExitPlanMode":
		stage = "plan_exit"
	// An explicit per-tool handoff owns the pause, but the first probe
	// still gets the existing planning hint.
	case (readTool(e.Tool) && config.batchMode(e.Tool) != "handoff") || e.Tool == "Bash":
		if hint, pause, handled, err := s.readCheckpoint(e, r, root, config.CheckpointMode()); handled || err != nil {
			return hint, pause, err
		}
		if r.Cooperation.LookupEligible {
			hint = lookupHint
		}
	case r.Cooperation.LookupEligible:
		hint = lookupHint
	}
	result, err := s.db.Exec(`INSERT INTO execution_signals(session,prompt,stage,request,call,action)
		VALUES(?,?,?,?,?,'suggest') ON CONFLICT DO NOTHING`, e.Session, root, stage, r.ID, e.Call)
	if err != nil {
		return "", false, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return "", false, err
	}
	return hint, false, nil
}

// A hard stop may have no subsequent SubagentStop. Surface the real failure
// once and do not count the client's retransmissions as newly launched work.
func (s *Store) finishExhaustedExecutor(r Record) error {
	_, err := s.db.Exec(`UPDATE cooperation_runs SET payload=json_set(payload,'$.status','budget_exhausted','$.updated_at',?)
		WHERE session=? AND prompt=? AND agent=? AND json_extract(payload,'$.role')='executor'
		AND json_extract(payload,'$.status')='running'`, time.Now().UTC().Format(time.RFC3339Nano), r.Session, r.Prompt, r.Agent)
	return err
}

// Only consume a successfully executed handback tool emitted by this exact
// worker. A background report never authorizes a foreground delivery step.
func (s *Store) recordExecutorReport(e batchEvent, r Record) error {
	var in struct{ Message string }
	if json.Unmarshal(e.Input, &in) != nil || strings.TrimSpace(in.Message) == "" {
		return nil
	}
	status := cooperationOutcome("executor", in.Message)
	if status == "unstructured" {
		return nil
	}
	// A Stop updates updated_at. Match the attempt that emitted the tool,
	// even if PostToolUse arrives later. A missing Start can only be the first.
	_, err := s.db.Exec(`UPDATE cooperation_runs SET payload=json_set(payload,'$.async_status',?1,'$.report_digest',?6,'$.report_call',?7,
		'$.status',CASE WHEN json_extract(payload,'$.status')='unstructured' THEN ?1 ELSE json_extract(payload,'$.status') END,
		'$.needs_design_reports',json_extract(payload,'$.needs_design_reports')+
			CASE WHEN json_extract(payload,'$.status')='unstructured' AND ?1='needs_design' THEN 1 ELSE 0 END)
		WHERE session=?2 AND prompt=?3 AND agent=?4 AND json_extract(payload,'$.role')='executor'
			AND json_extract(payload,'$.async_status') IS NULL AND json_extract(payload,'$.status') IN ('running','unstructured')
			AND json_extract(payload,'$.attempts')=?5`,
		status, r.Session, r.Prompt, r.Agent, max(1, r.Cooperation.WorkerAttempt), asyncReportDigest(in.Message), e.Call)
	return err
}
