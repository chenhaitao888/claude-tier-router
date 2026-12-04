package router

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const perfQuestion = "导出报告多了一次校验，这个调用是否串行，会多等多久？"

type reviewFixture struct {
	g          *Gateway
	s          *Store
	classifies int
	models     []string
}

func newReviewFixture(t *testing.T) *reviewFixture {
	t.Helper()
	g, s, _ := lookupFixture(t)
	f := &reviewFixture{g: g, s: s}
	g.Client.Transport = lookupTransport(func(r *http.Request) (*http.Response, error) {
		var request struct {
			Model    string
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		out := httptest.NewRecorder()
		status := "end_turn"
		content := []map[string]string{{"type": "text", "text": "fixture answer"}}
		if r.Header.Get("x-claude-code-session-id") == "" {
			f.classifies++
			var raw string
			if err := json.Unmarshal(request.Messages[0].Content, &raw); err != nil {
				t.Fatal(err)
			}
			var input struct{ Task string }
			if err := json.Unmarshal([]byte(raw), &input); err != nil || strings.Contains(raw, "flash-signature") {
				t.Fatal("classifier must receive bounded plain text", err)
			}
			text := `{"tier":"low","reason":"simple","confidence":0.9}`
			if input.Task == perfQuestion {
				text = `{"tier":"high","reason":"complex","confidence":0.91}`
			} else if input.Task == "帮我看看这个" {
				text = `{"tier":"high","reason":"uncertain","confidence":0.55}`
			}
			content[0]["text"] = text
		} else {
			f.models = append(f.models, request.Model)
			if r.Header.Get("x-claude-code-prompt-id") == "perf" && r.Header.Get("x-claude-code-agent-id") == "" {
				call := fmt.Sprintf("read-%d", len(f.models))
				status = "tool_use"
				content = []map[string]string{{"type": "tool_use", "name": "Read", "id": call}}
				if request.Model != g.Config.Low.Model || !strings.Contains(string(request.Messages[1].Content), "flash-signature") {
					t.Fatal("parent must keep Flash and its signed history")
				}
			}
		}
		jsonResponse(out, map[string]any{"type": "message", "model": request.Model, "content": content,
			"stop_reason": status, "usage": map[string]int{"input_tokens": 10, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 7}})
		return out.Result(), nil
	})
	return f
}

func lockedQuestion(prompt, user string, agentTools bool) *http.Request {
	tools := ""
	if agentTools {
		tools = `,"tools":[{"name":"Agent"}]`
	}
	r := request(fmt.Sprintf(`{"model":"router-coordinator","max_tokens":100,"messages":[
		{"role":"user","content":"列出字段"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"Flash history","signature":"flash-signature"}]},
		{"role":"user","content":%q}]%s}`, user, tools))
	r.Header.Set("x-claude-code-prompt-id", prompt)
	return r
}

func reviewHook(t *testing.T, g *Gateway, e questionReviewEvent) string {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	w := coopSend(t, g, httptest.NewRequest("POST", "http://localhost"+QuestionReviewHookPath, strings.NewReader(string(b))), 200)
	var resp struct {
		Decision string
		Reason   string
		Output   struct{ AdditionalContext string } `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Decision == "block" && strings.Contains(resp.Reason, ReviewerModel) {
		return "stop_nudge"
	}
	if strings.Contains(resp.Output.AdditionalContext, ReviewerModel) {
		return "hint"
	}
	return "pass"
}

func TestLockedQuestionReassessedOnceAndUsesIndependentReviewer(t *testing.T) {
	f := newReviewFixture(t)
	g, s := f.g, f.s
	coopSend(t, g, coopRequest(CoordinatorModel, "列出字段", ""), 200)
	coopSend(t, g, lockedQuestion("perf", perfQuestion, true), 200)
	if f.classifies != 1 {
		t.Fatal("new locked question should be classified once", f.classifies)
	}
	records, err := s.TaskRecords("session", "perf", 10)
	if err != nil || len(records) != 2 || records[0].Decision.Recommended != "high" ||
		records[0].Decision.Classifier != "low_model" || records[0].Actual != "low" ||
		records[0].Decision.SwitchBlockedReason != "protected_history_requires_same_model" {
		t.Fatal("decision must distinguish classification, the history constraint and the selected tier", records, err)
	}

	tool := questionReviewEvent{Session: "session", Event: "PreToolUse", Tool: "Read", Call: "read-2"}
	for _, bad := range []questionReviewEvent{
		{Session: "wrong", Event: tool.Event, Tool: tool.Tool, Call: tool.Call},
		{Session: tool.Session, Event: tool.Event, Tool: tool.Tool, Call: tool.Call, Prompt: "task"},
		{Session: tool.Session, Event: tool.Event, Tool: tool.Tool, Call: tool.Call, Agent: "worker"},
	} {
		if reviewHook(t, g, bad) != "pass" {
			t.Fatal("unrelated hook must pass", bad)
		}
	}
	// PreToolUse can use the unique tool call binding even without a prompt ID.
	if reviewHook(t, g, tool) != "hint" || reviewHook(t, g, tool) != "pass" {
		t.Fatal("expected one review hint for the exact request")
	}

	stop := questionReviewEvent{Session: "session", Prompt: "perf", Event: "Stop"}
	noPrompt, active := stop, stop
	noPrompt.Prompt, active.StopActive = "", true
	if reviewHook(t, g, noPrompt) != "pass" || reviewHook(t, g, active) != "pass" ||
		reviewHook(t, g, stop) != "stop_nudge" || reviewHook(t, g, stop) != "pass" {
		t.Fatal("stop fallback must require exact prompt identity and run at most once")
	}

	coopHook(t, g, "session", "perf", "opus-review", "reviewer", "SubagentStart", "")
	worker := coopRequest(ReviewerModel, "Review concurrency and timeout evidence", "opus-review")
	worker.Header.Set("x-claude-code-prompt-id", "perf")
	coopSend(t, g, worker, 200)
	coopHook(t, g, "session", "perf", "opus-review", "reviewer", "SubagentStop",
		`{"status":"changes_required","checks":["checked source"],"findings":["timeout is configurable"],"limitations":[]}`)
	coopSend(t, g, lockedQuestion("perf", perfQuestion, true), 200)
	if f.classifies != 1 || !reflect.DeepEqual(f.models, []string{g.Config.Low.Model, g.Config.Low.Model, g.Config.High.Model, g.Config.Low.Model}) {
		t.Fatal("review must be independent and retries must reuse the review", f.classifies, f.models)
	}
	tasks, err := s.Tasks(g.Config, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks.Tasks {
		if task.Prompt != "perf" {
			continue
		}
		q := task.QuestionReview
		if !q.needsReviewer() || q.Confidence != 0.91 || !q.Hinted || !q.StopNudge ||
			task.ClassifierRequests != 1 || len(task.CooperationRuns) != 1 || task.CooperationStages["review"].Usage.High.Requests != 1 {
			t.Fatal("dashboard should distinguish recommendation and observed review", task)
		}
		return
	}
	t.Fatal("question missing from the dashboard")
}

// An executor can release the signed parent's review lock only on its verified return.
func TestLockedComplexQuestionPlansOnHighAfterExecutorReturn(t *testing.T) {
	f := newReviewFixture(t)
	g := f.g
	warm := coopRequest(CoordinatorModel, "列出字段", "")
	warm.Header.Set("x-claude-code-prompt-id", "warm")
	coopSend(t, g, warm, 200)
	coopSend(t, g, lockedQuestion("task", perfQuestion, true), 200)
	check := func(r *http.Request, want string) {
		t.Helper()
		coopSend(t, g, r, 200)
		if got := f.models[len(f.models)-1]; got != want || f.classifies != 1 {
			t.Fatalf("model %s want %s, paid classifications %d", got, want, f.classifies)
		}
	}
	low := g.Config.Low.Model
	coopHook(t, g, "session", "task", "worker-1", "executor", "SubagentStart", "")
	check(lockedQuestion("task", perfQuestion, true), low)
	coopHook(t, g, "session", "task", "worker-1", "executor", "SubagentStop", `{"status":"needs_design"}`)
	agentReceipt(t, g, "worker-1", "executor", "exec-result", "judgment")
	check(lockedQuestion("task", perfQuestion, true), low)
	body := strings.Replace(returnedLookup, "分析架构", perfQuestion, 1)
	body = strings.Replace(body, `"type":"tool_use"`, `"type":"thinking","signature":"flash-signature","thinking":"fixture"},{"type":"tool_use"`, 1)
	check(request(body), low) // call1 belongs to a different tool call
	body = strings.ReplaceAll(body, "call1", "exec-result")
	// A new event after the receipt is not part of the tool-result round.
	later := strings.TrimSuffix(body, "]}") + `,{"role":"system","content":"[SYSTEM NOTIFICATION - NOT USER INPUT] other job"}]}`
	check(request(later), low)
	partial := strings.Replace(body, `"name":"Agent","id":"exec-result","input":{}}`, `"name":"Agent","id":"exec-result","input":{}},{"type":"tool_use","name":"Read","id":"pending","input":{}}`, 1)
	check(request(partial), low)
	check(request(body), g.Config.High.Model)
}

func TestLockedQuestionSimpleUnknownAndNotifications(t *testing.T) {
	f := newReviewFixture(t)
	g := f.g
	coopSend(t, g, coopRequest(CoordinatorModel, "列出字段", ""), 200)
	for _, tc := range []struct{ prompt, question, tier string }{
		{"simple", "刚才第二点是什么意思？", "low"},
		{"unknown", "帮我看看这个", ""},
	} {
		coopSend(t, g, lockedQuestion(tc.prompt, tc.question, true), 200)
		q, err := f.s.questionReview("session", tc.prompt)
		if err != nil || q == nil || q.Tier != tc.tier || q.needsReviewer() ||
			reviewHook(t, g, questionReviewEvent{Session: "session", Prompt: tc.prompt, Event: "Stop"}) != "pass" {
			t.Fatal(tc, q, err)
		}
	}
	for _, tc := range []struct{ prompt, text string }{
		{"notification", "<system-reminder>\n[SYSTEM NOTIFICATION - NOT USER INPUT]\n<task-notification><tool-use-id>known</tool-use-id></task-notification>\n</system-reminder>"},
		{"stop-feedback", "Stop hook feedback:\nResume the previous answer"},
		{"retry", "[Your previous response had no visible output. Please continue and produce a user-visible response.]"},
	} {
		coopSend(t, g, lockedQuestion(tc.prompt, tc.text, true), 200)
	}
	if f.classifies != 2 {
		t.Fatal("synthetic events must not be reassessed", f.classifies)
	}
}

func TestLockedQuestionNoAgentAndExistingReviewer(t *testing.T) {
	f := newReviewFixture(t)
	g := f.g
	coopSend(t, g, coopRequest(CoordinatorModel, "列出字段", ""), 200)
	coopSend(t, g, lockedQuestion("perf", perfQuestion, false), 200)
	stop := questionReviewEvent{Session: "session", Prompt: "perf", Event: "Stop"}
	tool := questionReviewEvent{Session: "session", Event: "PreToolUse", Tool: "Read", Call: "read-2"}
	if reviewHook(t, g, stop) != "pass" || reviewHook(t, g, tool) != "pass" {
		t.Fatal("must not request a missing Agent tool")
	}
	coopSend(t, g, lockedQuestion("perf", perfQuestion, true), 200)
	coopHook(t, g, "session", "perf", "already-started", "reviewer", "SubagentStart", "")
	tool.Call = "read-3"
	if reviewHook(t, g, stop) != "pass" || reviewHook(t, g, tool) != "pass" {
		t.Fatal("do not prompt again while a reviewer already owns the question")
	}
}

func TestQuestionReviewPreservesExplicitUpgrades(t *testing.T) {
	for _, tc := range []struct {
		name, text       string
		image, delegated bool
	}{
		{"complexity", "设计跨模块架构", false, false}, {"capability", "查看附件", true, false}, {"capability_after_review", "查看附件", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReviewFixture(t)
			coopSend(t, f.g, coopRequest(CoordinatorModel, "列出字段", ""), 200)
			coopSend(t, f.g, lockedQuestion("mixed", perfQuestion, true), 200)
			if tc.delegated {
				coopHook(t, f.g, "session", "mixed", "reviewer-1", "reviewer", "SubagentStart", "")
			}
			r := lockedQuestion("mixed", tc.text, true)
			if tc.image {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				r.Body = io.NopCloser(strings.NewReader(strings.Replace(string(raw), fmt.Sprintf("%q", tc.text), `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]`, 1)))
			}
			coopSend(t, f.g, r, 200)
			if f.models[len(f.models)-1] != f.g.Config.High.Model || f.classifies != 1 {
				t.Fatalf("explicit upgrade lost: %v; classifier calls %d", f.models, f.classifies)
			}
		})
	}
}

func TestQuestionReviewReusesSimpleVerdictAndIgnoresUnlockedStop(t *testing.T) {
	f := newReviewFixture(t)
	coopSend(t, f.g, coopRequest(CoordinatorModel, "列出字段", ""), 200)
	for range 2 {
		coopSend(t, f.g, lockedQuestion("simple", "第二项是什么意思", true), 200)
	}
	records, err := f.s.TaskRecords("session", "simple", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		if r.Kind == "inference" && r.Decision.Recommended != "low" {
			t.Errorf("simple question became %s on retry", r.Decision.Recommended)
		}
	}
	coopSend(t, f.g, lockedQuestion("mixed", perfQuestion, true), 200)
	r := request(`{"model":"router-coordinator","tools":[{"name":"Agent"}],"messages":[{"role":"user","content":"解释这段注释"}]}`)
	r.Header.Set("x-claude-code-prompt-id", "mixed")
	coopSend(t, f.g, r, 200)
	if got := reviewHook(t, f.g, questionReviewEvent{Session: "session", Prompt: "mixed", Event: "Stop"}); got != "pass" {
		t.Fatal("stale assessment blocked an unlocked turn", got)
	}
	if f.classifies != 2 {
		t.Fatal("unexpected paid assessments", f.classifies)
	}
}

func TestQuestionReviewSharesVerifiedContinuation(t *testing.T) {
	f := newReviewFixture(t)
	coopSend(t, f.g, coopRequest(CoordinatorModel, "列出字段", ""), 200)
	w := coopSend(t, f.g, lockedQuestion("perf", perfQuestion, true), 200)
	// Simulate a second, explicitly observed background tool from this reply.
	rec := Record{ID: w.Header().Get("x-router-request-id"), Session: "session"}
	if err := f.s.bindDelegationTool(rec, "job-id", "Bash"); err != nil {
		t.Fatal(err)
	}
	notice := "<system-reminder>" + backgroundNotificationMarker + "<task-notification><tool-use-id>job-id</tool-use-id></task-notification></system-reminder>"
	coopSend(t, f.g, lockedQuestion("child", notice, true), 200)
	if f.classifies != 1 {
		t.Fatal(f.classifies)
	}
	q, err := f.s.questionReview("session", "child")
	if err != nil || !q.needsReviewer() {
		t.Fatal(q, err)
	}
	if got := reviewHook(t, f.g, questionReviewEvent{Event: "Stop", Session: "session", Prompt: "child"}); got != "stop_nudge" {
		t.Fatal(got)
	}
	if got := reviewHook(t, f.g, questionReviewEvent{Event: "Stop", Session: "session", Prompt: "perf"}); got != "pass" {
		t.Fatal("root nudge repeated", got)
	}
}

func TestLockedReviewRespectsOptOutAndOrdinaryRouting(t *testing.T) {
	for _, tc := range []string{"opt-out", "classifier-off", "ordinary"} {
		t.Run(tc, func(t *testing.T) {
			f := newReviewFixture(t)
			f.g.Config.Cooperation.DisableLockedQuestionReview = tc == "opt-out"
			f.g.Config.Classifier.Enabled = tc != "classifier-off"
			coopSend(t, f.g, coopRequest(CoordinatorModel, "列出字段", ""), 200)
			r := lockedQuestion("mixed", perfQuestion, true)
			if tc == "ordinary" {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				r.Body = io.NopCloser(strings.NewReader(strings.Replace(string(raw), CoordinatorModel, "router-auto", 1)))
			}
			coopSend(t, f.g, r, 200)
			q, err := f.s.questionReview("session", "mixed")
			if err != nil || q != nil || f.classifies != 0 || f.models[len(f.models)-1] != f.g.Config.Low.Model {
				t.Fatal(q, err, f.classifies, f.models)
			}
		})
	}
}
