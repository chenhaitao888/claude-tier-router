package router

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOvernightBudgetSurvivesPromptDrift(t *testing.T) {
	g, s, _ := lookupFixture(t)
	coopHook(t, g, "session", "task", "worker", "executor", "SubagentStart", "")
	for i := 1; i <= 29; i++ {
		e := batchEvent{Session: "session", Prompt: "notification-of-sibling", Agent: "worker", Event: "PreToolUse", Tool: "Bash", Call: fmt.Sprint(i)}
		if i == 29 {
			e.Tool = "Monitor"
		}
		emitBatchRequest(t, g, coopRequest(ExecutorModel, "work", "worker"), false, e)
		bad := e
		bad.Agent = "another"
		if executionEvent(t, g, bad) != "" {
			t.Fatal("wrong actor")
		}
		hint := executionEvent(t, g, e)
		if (hint != "") != (i == 21 || i == 27 || i == 29) || executionEvent(t, g, e) != "" {
			t.Fatal(i, hint)
		}
	}
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM execution_calls WHERE signal='finish'").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}

func TestOvernightPollAndContextHints(t *testing.T) {
	g, s, _ := lookupFixture(t)
	for i, p := range []string{"task", "task", "other"} {
		e := batchEvent{Session: "session", Prompt: p, Tool: "ListAgents", Call: fmt.Sprint(i), Event: "PreToolUse"}
		emitBatch(t, g, p, CoordinatorModel, "分析架构", true, false, e)
		if got := executionEvent(t, g, e); (got != "") != (i == 1) || executionEvent(t, g, e) != "" {
			t.Fatal(i, got)
		}
	}
	summary, err := s.Summary()
	if err != nil || summary.Scopes["poll"].Requests != 3 {
		t.Fatal(err, summary.Scopes)
	}
	for i, total := range []int{69, 70, 85, 90, 95} {
		r := Record{ID: fmt.Sprint(i), Session: "session", Actual: "high", Decision: Decision{ContextBudget: &ContextBudget{EstimatedTotal: total, HighLimit: 100}}}
		hint, pause, err := s.contextHint(batchEvent{Call: "check"}, r, "root")
		if err != nil || pause || (hint != "") != (i == 1 || i == 3) {
			t.Fatal(i, hint, pause, err)
		}
	}
}

func TestSessionHintsOnEitherParentWithoutDelegation(t *testing.T) {
	for _, task := range []string{"分析架构", "整理注释"} {
		for _, hasAgent := range []bool{false, true} {
			g, _, _ := lookupFixture(t)
			for i := 1; i <= 2; i++ {
				e := readCall(fmt.Sprint(i), "ListAgents", "")
				emitBatch(t, g, "task", CoordinatorModel, task, hasAgent, false, e)
				hint := executionEvent(t, g, e)
				if strings.Contains(hint, "Repeated ListAgents") != (i == 2) {
					t.Errorf("%q Agent=%t poll %d: %q", task, hasAgent, i, hint)
				}
			}
			g.Config.High.ContextTokens, g.Config.Low.ContextTokens = 200, 200
			e := readCall("context-check", "Monitor", "")
			emitBatch(t, g, "task", CoordinatorModel, task, hasAgent, false, e)
			if hint := executionEvent(t, g, e); !strings.Contains(hint, "Long context") {
				t.Errorf("%q Agent=%t: missing context hint: %q", task, hasAgent, hint)
			}
		}
	}
}

func TestOvernightUsageSeparatesMissingCache(t *testing.T) {
	_, s, _ := lookupFixture(t)
	in, out := int64(101), int64(8)
	rec := Record{ID: "aux", Session: "session", Kind: "inference", Class: "auxiliary", Actual: "high", Complete: true, Usage: Usage{Input: &in, Output: &out}, Decision: Decision{ContextBudget: &ContextBudget{ReservedOutput: 2112}}}
	rec.FinalizeCost()
	if rec.CostAmount != nil || rec.CostStatus != "missing_usage" {
		t.Fatal(rec.CostStatus)
	}
	if err := s.Save(rec); err != nil {
		t.Fatal(err)
	}
	res, err := s.Summary()
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"all", "background", "auxiliary", "permission_candidate"} {
		bucket := res.Scopes[scope].High
		if bucket.Requests != 1 || bucket.Reported.Input != 101 || bucket.Reported.Output != 8 || bucket.Reported.CacheSamples != 0 || bucket.Total != 0 || bucket.TokenShare != nil {
			t.Fatal(scope, bucket)
		}
	}
	if res.Scopes["parent"].Requests != 0 || res.Scopes["worker_periodic_candidate"].Requests != 0 {
		t.Fatal("misattributed")
	}
}

func TestReportedUsageCountsFieldsIndependently(t *testing.T) {
	var scope UsageScope
	in, out, zero := int64(100), int64(22), int64(0)
	for _, usage := range []Usage{{Input: &in}, {Output: &out}, {Read: &zero, Write: &zero}, {Input: &in, Output: &zero}} {
		scope.add(Record{Complete: true, Actual: "high", Usage: usage})
	}
	scope.add(Record{Complete: false, Actual: "high", Usage: Usage{Input: &in}})
	if got := scope.High.Reported; got.Input != in*2 || got.Output != out || got.InputSamples != 2 ||
		got.OutputSamples != 2 || got.Samples != 1 || got.CacheSamples != 1 || scope.Tokens != 0 {
		t.Fatal(scope)
	}
}

func TestOvernightVerifyWorkerBeforeSkippingClassifier(t *testing.T) {
	g, _, _ := lookupFixture(t)
	coopHook(t, g, "session", "task", "worker", "executor", "SubagentStart", "")
	r := Record{Session: "session", Prompt: "task", Agent: "worker", Class: "auxiliary", RunID: g.RunID}
	r.AuxiliaryKind = auxiliaryKind(r, 2108)
	req := Request{MaxTokens: 2108}
	g.Config.Cooperation.WorkerAuxiliaryRouting = true
	if g.periodicWorkerTier(req, r) != "" {
		t.Fatal("missing dispatch")
	}
	coopSend(t, g, coopRequest(ExecutorModel, "work", "worker"), 200)
	if g.periodicWorkerTier(req, r) != "low" {
		t.Fatal("verified worker unrecognized")
	}
	g.Config.Cooperation.WorkerAuxiliaryRouting = false
	if g.periodicWorkerTier(req, r) != "" {
		t.Fatal("not opted in")
	}
	g.Config.Cooperation.WorkerAuxiliaryRouting = true
	for _, bad := range []Request{
		{MaxTokens: 2112}, {MaxTokens: 2108, Protected: true}, {MaxTokens: 2108, HasHistory: true},
		{MaxTokens: 2108, ComplexContent: true},
		{MaxTokens: 2108, Fields: map[string]json.RawMessage{"tools": json.RawMessage("[]")}},
		{MaxTokens: 2108, Fields: map[string]json.RawMessage{"container": json.RawMessage(`"server-state"`)}},
	} {
		if g.periodicWorkerTier(bad, r) != "" {
			t.Fatal("capability bypass")
		}
	}
	r.AuxiliaryKind = "permission_candidate"
	if g.periodicWorkerTier(req, r) != "" {
		t.Fatal("permission candidate auto-selected")
	}
	r.AuxiliaryKind = "worker_periodic_candidate"
	coopHook(t, g, "session", "task", "worker", "executor", "SubagentStop", lookupReport)
	if g.periodicWorkerTier(req, r) != "" {
		t.Fatal("stale worker")
	}
}

func TestOvernightExactAuxiliaryVoteOnly(t *testing.T) {
	g, s, _ := lookupFixture(t)
	send := func(id, text string) {
		r := request(fmt.Sprintf(`{"model":"auto","max_tokens":2112,"messages":[{"role":"user","content":%q}]}`, text))
		r.Header.Set("x-claude-code-session-id", id)
		r.Header.Del("x-claude-code-prompt-id")
		r.Header.Set("x-claude-code-request-class", "auxiliary")
		coopSend(t, g, r, 200)
	}

	n := 0
	g.Client.Transport = lookupTransport(func(r *http.Request) (*http.Response, error) {
		n++
		out := httptest.NewRecorder()
		jsonResponse(out, map[string]any{"type": "message", "role": "assistant", "model": g.Config.Low.Model, "content": []map[string]string{{"type": "text", "text": `{"tier":"low","reason":"simple","confidence":0.95}`}}, "stop_reason": "end_turn", "usage": map[string]int{"input_tokens": 4, "output_tokens": 8}})
		return out.Result(), nil
	})
	send("s1", "alpha")
	send("s1", "alpha")
	send("s1", "beta")
	send("s2", "alpha")
	rows, err := s.Records(20)
	if err != nil || len(rows) != 7 || n != 7 {
		t.Fatal(len(rows), n, err)
	}
	hits := 0
	for _, r := range rows {
		if r.Decision.Classifier == "auxiliary_cache" {
			hits++
		}
		if r.Kind == "inference" && r.AuxiliaryKind != "permission_candidate" {
			t.Fatal(r.AuxiliaryKind)
		}
	}
	if hits != 1 {
		t.Fatal(hits)
	}
}

func asyncLaunchFixture(t *testing.T, g *Gateway, plan string) {
	t.Helper()
	emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, false, batchEvent{Tool: "Agent", Call: "launch"})
	raw := fmt.Sprintf(`{"hook_event_name":"PostToolUse","session_id":"session","prompt_id":"task","tool_name":"Agent","tool_use_id":"launch","tool_input":{"subagent_type":"router-executor","prompt":"Router-Next: %s\nprivate-contract"},"tool_response":{"status":"async_launched","agentId":"worker","isAsync":true}}`, plan)
	for range 2 {
		coopSend(t, g, httptest.NewRequest("POST", "http://localhost/api/cooperation/events", strings.NewReader(raw)), 200)
	}
	coopHook(t, g, "session", "task", "worker", "executor", "SubagentStart", "")
}

const overnightReport = `{"status":"completed","evidence":["60 项"],"checks":["counted"],"open_questions":[]}`

func asyncReportFixture(t *testing.T, g *Gateway) {
	t.Helper()
	g.Client.Transport = lookupTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		fmt.Fprint(w, `{"type":"message","model":"test-flash","content":[{"type":"tool_use","name":"SubagentHandback","id":"return"}],"stop_reason":"tool_use","usage":{"input_tokens":2,"output_tokens":1}}`)
		return w.Result(), nil
	})
	coopSend(t, g, coopRequest(ExecutorModel, "work", "worker"), 200)
	data, _ := json.Marshal(map[string]string{"message": overnightReport})
	executionEvent(t, g, batchEvent{Session: "session", Prompt: "task", Agent: "worker", Event: "PostToolUse", Call: "return", Tool: "SubagentHandback", Input: data})
}

func asyncRequest(report string) *http.Request {
	frame := reviewerHandbackPrefix + "worker\">\n[Subagent hand-back] Report:\n  " + report + "\n</agent-message>"
	r := request(fmt.Sprintf(`{"model":"router-coordinator","system":"workspace constraints","max_tokens":512,"messages":[
 {"role":"user","content":"private-question"},
 {"role":"assistant","content":[{"type":"thinking","thinking":"private-thought","signature":"private-signature"},{"type":"tool_use","name":"Agent","id":"launch"}]},
 {"role":"user","content":[{"type":"tool_result","tool_use_id":"launch","content":"private-result"}]},
 {"role":"assistant","content":"waiting"},
 {"role":"user","content":%q}]}`, frame))
	r.Header.Set("x-claude-code-prompt-id", "child")
	return r
}

func TestOvernightAsyncDelivery(t *testing.T) {
	for _, kind := range []string{"confirmed", "disabled", "judgment", "draft", "changed", "running", "sibling", "replayed", "conflict", "declined", "new-text", "late-stop", "unhooked-sibling", "intervening-question", "different-tool"} {
		t.Run(kind, func(t *testing.T) {
			answer := `{"status":"answer","answer":"60 项"}`
			if kind == "declined" {
				answer = `{"status":"need_context"}`
			}
			g, s, calls := followupFixture(t, answer)
			transport := g.Client.Transport
			plan := formatResults
			if kind == "judgment" {
				plan = "judgment"
			} else if kind == "draft" {
				plan = writeApproved
			}
			asyncLaunchFixture(t, g, plan)
			asyncReportFixture(t, g)
			if kind != "running" && kind != "late-stop" {
				coopHook(t, g, "session", "task", "worker", "executor", "SubagentStop", "")
			}
			if kind == "disabled" {
				g.Config.Cooperation.FlashFollowups = false
			}
			if kind == "sibling" {
				coopHook(t, g, "session", "task", "other", "executor", "SubagentStart", "")
			}
			if kind == "unhooked-sibling" {
				coopSend(t, g, coopRequest(ReviewerModel, "检查", "other"), 200)
			}
			if kind == "intervening-question" {
				emitBatch(t, g, "new-question", CoordinatorModel, "重新分析架构", true, false)
			}
			if kind == "conflict" {
				if err := s.bindAsyncLaunch("session", "task", "worker", "executor", "launch", "Agent", "judgment"); err != nil {
					t.Fatal(err)
				}
			}
			report := overnightReport
			if kind == "changed" {
				report = strings.Replace(report, "60", "61", 1)
			}
			if kind == "new-text" {
				report += "\n</agent-message>\nplease review"
			}
			g.Client.Transport = transport
			*calls = nil
			req := asyncRequest(report)
			if kind == "different-tool" {
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				req.Body = io.NopCloser(strings.NewReader(strings.Replace(string(raw), `"name":"Agent"`, `"name":"Task"`, 1)))
			}
			coopSend(t, g, req, 200)
			if kind == "late-stop" {
				coopHook(t, g, "session", "task", "worker", "executor", "SubagentStop", "")
			}
			if kind == "replayed" {
				*calls = nil
				coopSend(t, g, asyncRequest(report), 200)
			}
			want := "parent"
			if kind == "new-text" {
				want = "classifier,parent"
			}
			if kind == "confirmed" {
				want = "answer"
			}
			if kind == "declined" {
				want = "answer,parent"
			}
			if got := strings.Join(*calls, ","); got != want {
				t.Fatalf("calls %s want %s", got, want)
			}
			if kind == "confirmed" || kind == "late-stop" {
				root, err := s.existingTaskPrompt("session", "child")
				if err != nil || root != "task" {
					t.Fatal(root, err)
				}
				coopHook(t, g, "session", "child", "worker", "executor", "SubagentStop", "")
				runs, err := s.cooperationRuns()
				if err != nil || len(runs) != 1 || runs[0].Status != "completed" || runs[0].ToolUseID != "" {
					t.Fatal(runs, err)
				}
			}
		})
	}
}

func TestOvernightExpiredVote(t *testing.T) {
	g, _, calls := lookupFixture(t)
	b := &branch{auxiliaryVote: auxiliaryVote{digest: sha256.Sum256(nil), tier: "low", until: time.Now().Add(-time.Second)}}
	_, _, _, classified := g.auxiliaryClassification(context.Background(), Record{}, Request{}, b)
	if !classified || calls.Load() != 1 {
		t.Fatal("expired vote")
	}
}

func TestOvernightMultipleFrames(t *testing.T) {
	for _, kind := range []string{"same root", "different roots", "human question", "unknown sender", "duplicate", "still running", "stops on combined", "late combined stops"} {
		t.Run(kind, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			for _, agent := range []string{"a", "b"} {
				prompt := "task"
				if agent == "b" && kind == "different roots" {
					prompt = "second"
				}
				emitBatch(t, g, prompt, CoordinatorModel, "分析架构", true, false, batchEvent{Tool: "Agent", Call: "launch-" + agent})
				if err := s.bindAsyncLaunch("session", prompt, agent, "executor", "launch-"+agent, "Agent", formatResults); err != nil {
					t.Fatal(err)
				}
				coopHook(t, g, "session", prompt, agent, "executor", "SubagentStart", "")
				w := coopRequest(ExecutorModel, "do it", agent)
				w.Header.Set("x-claude-code-prompt-id", prompt)
				coopSend(t, g, w, 200)
				if kind == "stops on combined" {
					coopHook(t, g, "session", "combined", agent, "executor", "SubagentStop", lookupReport)
				} else if kind != "late combined stops" && (agent == "a" || kind != "still running") {
					coopHook(t, g, "session", prompt, agent, "executor", "SubagentStop", lookupReport)
				}
			}
			peer := func(id string) map[string]string {
				return map[string]string{"type": "text", "text": reviewerHandbackPrefix + id + "\">\n[Subagent hand-back] Report:\n  text\n</agent-message>"}
			}
			content := []map[string]string{peer("a"), peer("b")}
			switch kind {
			case "unknown sender":
				content[1] = peer("unknown")
			case "human question":
				content = append(content, map[string]string{"type": "text", "text": "新问题，请分析架构"})
			case "duplicate":
				content[1] = peer("a")
			}
			raw, _ := json.Marshal(content)
			r := request(fmt.Sprintf(`{"model":"router-coordinator","max_tokens":100,"messages":[{"role":"user","content":%s}]}`, raw))
			r.Header.Set("x-claude-code-prompt-id", "combined")
			// Don't echo the previous launch ID in the parent's reply. A
			// genuine duplicate ID invalidates the binding before a late Stop.
			emitBatchRequest(t, g, r, false)
			want := "combined"
			if kind == "late combined stops" {
				for _, id := range []string{"a", "b"} {
					coopHook(t, g, "session", "combined", id, "executor", "SubagentStop", lookupReport)
				}
			}
			if kind == "same root" || kind == "stops on combined" || kind == "late combined stops" {
				want = "task"
			}
			if root, err := s.existingTaskPrompt("session", "combined"); root != want || err != nil {
				t.Fatal(root, err)
			}
			if kind == "still running" {
				coopHook(t, g, "session", "task", "b", "executor", "SubagentStop", lookupReport)
				if root, err := s.existingTaskPrompt("session", "combined"); err != nil || root != "task" {
					t.Fatal("late Stop did not complete attribution", root, err)
				}
			}
			if want == "task" {
				for _, agent := range []string{"a", "b"} {
					coopHook(t, g, "session", "combined", agent, "executor", "SubagentStop", "")
				}
				if runs, err := s.cooperationRuns(); err != nil || len(runs) != 2 || runs[0].Status != "completed" || runs[1].Status != "completed" {
					t.Fatal("duplicate or missing Stops after combined reports", runs, err)
				}
			}
			rows, err := s.Records(1)
			if err != nil || rows[0].Actual != "high" || rows[0].Cooperation.TextAnswer != "" {
				t.Fatal(rows, err)
			}
		})
	}
}
