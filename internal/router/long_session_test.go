package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func executionEvent(t *testing.T, g *Gateway, e batchEvent) string {
	t.Helper()
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	w := coopSend(t, g, httptest.NewRequest("POST", "http://localhost"+ExecutionHookPath, bytes.NewReader(raw)), 200)
	var reply struct {
		Output map[string]string `json:"hookSpecificOutput"`
	}
	if err = json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Output["permissionDecision"] == "deny" {
		return "deny"
	}
	return reply.Output["additionalContext"]
}

func TestLongSessionExecutorBudgetAndRecovery(t *testing.T) {
	g, s, _ := lookupFixture(t)
	g.Config.Classifier.Enabled = false
	if g.Config.Cooperation.ExecutorLimit() != 30 {
		t.Fatal("unexpected default")
	}
	coopHook(t, g, "session", "task", "w", "executor", "SubagentStart", "")
	for i := 1; i <= 30; i++ {
		call := fmt.Sprintf("call-%d", i)
		e := batchEvent{Session: "session", Prompt: "task", Agent: "w", Event: "PreToolUse", Tool: "Read", Call: call}
		emitBatchRequest(t, g, coopRequest(ExecutorModel, "work", "w"), i%2 == 0, e)
		wrong := e
		wrong.Agent = "sibling"
		if executionEvent(t, g, wrong) != "" {
			t.Fatal("worker hint crossed agent boundary")
		}
		got := executionEvent(t, g, e)
		switch i {
		case 21:
			if !strings.Contains(got, "9 of 30") || !strings.Contains(got, "partial") {
				t.Fatal(i, got)
			}
		case 27, 29:
			if !strings.Contains(got, "Return your structured report") {
				t.Fatal(i, got)
			}
		default:
			if got != "" {
				t.Fatal(i, got)
			}
		}
		if executionEvent(t, g, e) != "" {
			t.Fatal("duplicate budget hint", i)
		}
	}
	for range 2 {
		w := coopSend(t, g, coopRequest(ExecutorModel, "again", "w"), 400)
		if w.Header().Get("x-should-retry") != "false" || !strings.Contains(w.Body.String(), "cooperation_executor_budget") {
			t.Fatal(w)
		}
	}
	run, err := s.cooperationRun("session", "task", "w")
	if err != nil || run.Status != "budget_exhausted" || run.Attempts != 1 {
		t.Fatal(run, err)
	}
	e := batchEvent{Session: "session", Event: "PreToolUse", Tool: "Read", Call: "verify"}
	emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, true, e)
	if got := executionEvent(t, g, e); got != recoveryHint {
		t.Fatal(got)
	}
	e.Call = "again"
	emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, false, e)
	if got := executionEvent(t, g, e); got != "" {
		t.Fatal(got)
	}
	e.Call = "next-task"
	emitBatch(t, g, "next", CoordinatorModel, "分析架构", true, false, e)
	if got := executionEvent(t, g, e); got != planHint {
		t.Fatal(got)
	}
}

func TestLongSessionCustomBudgetAndConfig(t *testing.T) {
	c := testConfig()
	c.Cooperation.MaxExecutorRequests = 12
	c.Cooperation.ExecutionCheckpoint = "handoff"
	if c.Validate() != nil || c.Cooperation.ExecutorLimit() != 12 {
		t.Fatal("explicit configuration lost")
	}
	c.Cooperation.ExecutionCheckpoint = "invalid"
	if c.Validate() == nil {
		t.Fatal("invalid checkpoint accepted")
	}
	for used, want := range map[int]string{8: "", 9: "checkpoint", 10: "", 11: "finish", 12: ""} {
		if got := workerWarning(&CooperationTrace{ExecutorRequests: used, ExecutorLimit: 12}); got != want {
			t.Fatal(used, got)
		}
	}
}

func TestLongSessionEarlyCheckpoint(t *testing.T) {
	for _, mode := range []string{"suggest", "handoff", "off"} {
		g, s, _ := lookupFixture(t)
		g.Config.Classifier.Enabled = false
		g.Config.Cooperation.ExecutionCheckpoint = mode
		a := batchEvent{Session: "session", Event: "PreToolUse", Tool: "Edit", Call: "edit"}
		b := a
		b.Tool, b.Call = "Write", "write"
		emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, true, a, b)
		wrong := a
		wrong.Prompt = "other"
		if executionEvent(t, g, wrong) != "" {
			t.Fatal("cross-prompt signal")
		}
		one, two := executionEvent(t, g, a), executionEvent(t, g, b)
		if mode == "handoff" && (one != "deny" || two != "deny" || executionEvent(t, g, a) != "deny") {
			t.Fatal(mode, one, two)
		}
		if mode == "suggest" && (one != writeHint || two != "") {
			t.Fatal(mode, one, two)
		}
		if mode == "off" && (one != "" || two != "") {
			t.Fatal(mode, one, two)
		}
		a.Call = "retry"
		emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, false, a)
		if executionEvent(t, g, a) != "" {
			t.Fatal("next reply was blocked")
		}
		a.Call = "no-agent"
		emitBatch(t, g, "no-agent", CoordinatorModel, "分析架构", false, false, a)
		if executionEvent(t, g, a) != "" {
			t.Fatal("missing Agent tool")
		}
		res, err := s.Tasks(g.Config, 20)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range res.Tasks {
			if task.Prompt == "task" && mode != "off" && len(task.ExecutionSignals) != 1 {
				t.Fatal(task)
			}
		}
	}
}

func TestLongSessionOneWritePauseAcrossBothPolicies(t *testing.T) {
	g, _, _ := lookupFixture(t)
	g.Config.Cooperation.ExecutionCheckpoint = "handoff"
	g.Config.Cooperation.BatchTools = map[string]string{"Edit": "handoff"}
	first := batchEvent{Session: "session", Prompt: "task", Event: "PreToolUse", Tool: "Edit", Call: "first", Input: json.RawMessage(`{"x":"first"}`)}
	emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, true, first)
	if batchHook(t, g, first) != "pass" || executionEvent(t, g, first) != "deny" {
		t.Fatal("first write should pause")
	}
	second := first
	second.Call = "second"
	second.Input = json.RawMessage(`{"x":"second"}`)
	emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, false, second)
	if executionEvent(t, g, second) != "" || batchHook(t, g, second) == "handoff" {
		t.Fatal("the retry was paused again")
	}
}

func TestLongSessionRecoveryWithoutBatchRules(t *testing.T) {
	g, _, _ := lookupFixture(t)
	g.Config.Cooperation.BatchTools = map[string]string{}
	fail := batchEvent{Session: "session", Prompt: "task", Event: "PostToolUseFailure", Tool: "Agent", Call: "launch", Input: json.RawMessage(`{"subagent_type":"router-executor"}`)}
	emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, false, fail)
	batchHook(t, g, fail)
	retry := batchEvent{Session: "session", Event: "PreToolUse", Tool: "ToolSearch", Call: "lookup"}
	emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, false, retry)
	if got := executionEvent(t, g, retry); got != recoveryHint {
		t.Fatalf("missing recovery hint after executor launch failure: %q", got)
	}
}

func TestLongSessionConcurrentCheckpoint(t *testing.T) {
	g, s, _ := lookupFixture(t)
	g.Config.Classifier.Enabled = false
	calls := make([]batchEvent, 8)
	for i := range calls {
		calls[i] = batchEvent{Session: "session", Event: "PreToolUse", Tool: "Write", Call: fmt.Sprint(i)}
	}
	emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, true, calls...)
	var wg sync.WaitGroup
	results := make(chan string, len(calls))
	for _, e := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hint, _, err := s.executionSignal(e, g.Config.Cooperation)
			if err != nil {
				t.Error(err)
			}
			if hint != "" {
				results <- hint
			}
		}()
	}
	wg.Wait()
	if len(results) != 1 {
		t.Fatal("parallel calls produced duplicate prompts", len(results))
	}
}

func TestLongSessionAsyncExecutorHandback(t *testing.T) {
	for _, kind := range []string{"same", "linked", "new-frame", "stop-first"} {
		t.Run(kind, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Classifier.Enabled = false
			coopSend(t, g, coopRequest(CoordinatorModel, "分析架构", ""), 200)
			coopHook(t, g, "session", "task", "worker", "executor", "SubagentStart", "")
			event := batchEvent{Session: "session", Prompt: "task", Agent: "worker", Event: "PostToolUse", Tool: "SubagentHandback", Call: "return"}
			msg := `{"status":"completed","evidence":["private-check"],"open_questions":["uncertain"]}`
			event.Input, _ = json.Marshal(map[string]string{"message": msg})
			emitBatchRequest(t, g, coopRequest(ExecutorModel, "execute", "worker"), kind == "linked", event)
			stopPrompt := "task"
			if kind == "linked" {
				if _, err := s.db.Exec("INSERT INTO task_continuations VALUES('session','child','task')"); err != nil {
					t.Fatal(err)
				}
				stopPrompt = "child"
			}
			if kind == "new-frame" || kind == "stop-first" {
				stopPrompt = "child"
			}
			stop := func() { coopHook(t, g, "session", stopPrompt, "worker", "executor", "SubagentStop", "") }
			if kind == "stop-first" {
				stop()
			}
			bad := event
			bad.Agent = "other"
			executionEvent(t, g, bad)
			run, err := s.cooperationRun("session", "task", "worker")
			if err != nil || run.AsyncStatus != "" {
				t.Fatal(run, err)
			}
			executionEvent(t, g, event)
			if kind == "new-frame" || kind == "stop-first" {
				body := coopRequest(CoordinatorModel, reviewerHandbackPrefix+"worker\">\n[Subagent hand-back] Report:\n  text\n</agent-message>", "")
				body.Header.Set("x-claude-code-prompt-id", "child")
				coopSend(t, g, body, 200)
			}
			stop()
			stop()
			executionEvent(t, g, event)
			runs, err := s.cooperationRuns()
			if err != nil || len(runs) != 1 || runs[0].Status != "completed" || runs[0].Prompt != "task" || runs[0].DeliveryReady || runs[0].ToolUseID != "" {
				t.Fatal(runs, err)
			}
			raw, _ := json.Marshal(runs)
			if strings.Contains(string(raw), "private-check") {
				t.Fatal("worker evidence persisted")
			}
		})
	}
}

func TestLongSessionReplayedStopDoesNotEndResumedExecutor(t *testing.T) {
	for _, kind := range []string{"handback", "linked", "stop-before-link"} {
		t.Run(kind, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Classifier.Enabled = false
			emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, false, batchEvent{Tool: "Bash", Call: "wait"})
			start := func() {
				coopHook(t, g, "session", "task", "r", "executor", "SubagentStart", "")
				coopSend(t, g, coopRequest(ExecutorModel, "执行", "r"), 200)
			}
			stop := func() {
				coopHook(t, g, "session", "child", "r", "executor", "SubagentStop", `{"status":"needs_design"}`)
			}
			start()
			frame := notificationFor("wait")
			if kind == "handback" {
				frame = pendingFixtureFrame
			}
			if kind == "stop-before-link" {
				stop()
			}
			next := coopRequest(CoordinatorModel, frame, "")
			next.Header.Set("x-claude-code-prompt-id", "child")
			coopSend(t, g, next, 200)
			if kind != "stop-before-link" {
				stop()
			}
			runs, err := s.cooperationRuns()
			if err != nil || len(runs) != 1 || runs[0].Status != "needs_design" || runs[0].NeedsDesign != 1 {
				t.Fatalf("first Stop: %+v, %v", runs, err)
			}
			start()
			stop()
			runs, err = s.cooperationRuns()
			if err != nil || len(runs) != 1 || runs[0].Status != "running" || runs[0].NeedsDesign != 1 || runs[0].Attempts != 2 {
				t.Fatalf("replayed Stop: %+v, %v", runs, err)
			}
		})
	}
}

func TestLongSessionLateReportBelongsToItsOwnAttempt(t *testing.T) {
	g, s, _ := lookupFixture(t)
	event := batchEvent{Session: "session", Prompt: "task", Agent: "w", Event: "PostToolUse", Tool: "SubagentHandback"}
	send := func(call string) batchEvent {
		e := event
		e.Call = call
		coopHook(t, g, "session", "task", "w", "executor", "SubagentStart", "")
		emitBatchRequest(t, g, coopRequest(ExecutorModel, "执行", "w"), false, e)
		coopHook(t, g, "session", "task", "w", "executor", "SubagentStop", "")
		return e
	}
	old, current := send("previous"), send("current")
	old.Input, _ = json.Marshal(map[string]string{"message": `{"status":"completed"}`})
	current.Input, _ = json.Marshal(map[string]string{"message": `{"status":"needs_design"}`})
	executionEvent(t, g, old)
	executionEvent(t, g, current)
	executionEvent(t, g, current)
	run, err := s.cooperationRun("session", "task", "w")
	if err != nil || run == nil || run.Status != "needs_design" || run.AsyncStatus != "needs_design" || run.NeedsDesign != 1 || run.DeliveryReady {
		t.Fatal(run, err)
	}
}

func TestLongSessionHighParentTextAssessment(t *testing.T) {
	for _, media := range []bool{false, true} {
		f := newReviewFixture(t)
		g, s := f.g, f.s
		coopSend(t, g, coopRequest(CoordinatorModel, "分析并发架构", ""), 200)
		first := `"sensitive history"`
		if media {
			first = `[{"type":"text","text":"sensitive history"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]`
		}
		body := fmt.Sprintf(`{"model":"router-coordinator","max_tokens":100,"tools":[{"name":"Agent"}],"messages":[
			{"role":"user","content":%s},{"role":"assistant","content":[{"type":"thinking","signature":"sig","thinking":"secret"}]},
			{"role":"user","content":"列出字段"}]}`, first)
		original := g.Client.Transport
		g.Client.Transport = lookupTransport(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			if r.Header.Get("x-claude-code-session-id") == "" {
				if bytes.Contains(raw, []byte("sensitive history")) || bytes.Contains(raw, []byte("secret")) {
					t.Fatal("old content in new text assessment")
				}
			} else if !bytes.Equal(raw, []byte(strings.Replace(body, CoordinatorModel, g.Config.High.Model, 1))) {
				t.Fatal("original signed request changed")
			}
			return original.RoundTrip(r)
		})
		for range 2 {
			r := request(body)
			r.Header.Set("x-claude-code-prompt-id", "simple")
			coopSend(t, g, r, 200)
		}
		if f.classifies != 1 {
			t.Fatal("should classify once", f.classifies)
		}
		tasks, err := s.Tasks(g.Config, 10)
		if err != nil || tasks.Total != 2 {
			t.Fatal(err, tasks)
		}
		q := tasks.Tasks[0].QuestionReview
		if q == nil || q.Tier != "low" || !q.HighParent || q.HistoryMedia != media || tasks.Tasks[0].High != 2 {
			t.Fatal(q, tasks.Tasks[0])
		}
		g.Client.Transport = original
		continued := strings.TrimSuffix(body, `]}`) + `,{"role":"assistant","content":[{"type":"tool_use","name":"Read","id":"a"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"ok"}]}]}`
		rec := sendHandbackTurn(t, g, s, "simple", continued)
		if rec.Cooperation.TextAssessment != "classifier_simple" || rec.Cooperation.HistoricalMedia != media || rec.Actual != "high" || f.classifies != 1 {
			t.Fatal("lost the original text assessment on tool continuation", rec.Cooperation, f.classifies)
		}
		for i, last := range []string{`[{"type":"image"},{"type":"text","text":"read screenshot"}]`, `[{"type":"tool_result","tool_use_id":"a","content":"result"}]`, `"Stop hook feedback: retry"`} {
			r := request(strings.Replace(body, `"列出字段"`, last, 1))
			r.Header.Set("x-claude-code-prompt-id", fmt.Sprint(i))
			coopSend(t, g, r, 200)
		}
		if f.classifies != 1 {
			t.Fatal("media or synthetic event was reassessed")
		}
	}
}

func TestLongSessionAuxiliaryRejectsMixedOrigins(t *testing.T) {
	g, s, _ := lookupFixture(t)
	coopHook(t, g, "session", "task", "w", "executor", "SubagentStart", "")
	coopSend(t, g, coopRequest(ExecutorModel, "执行", "w"), 200)
	rows, err := s.Records(1)
	if err != nil {
		t.Fatal(err)
	}
	r := rows[0]
	aux := Record{Session: r.Session, Prompt: r.Prompt, Agent: r.Agent, RunID: r.RunID, Class: "auxiliary"}
	req := Request{RequestClass: "auxiliary", HasHistory: true, Protected: true, ProtectionReasons: []string{"thinking"}}
	if got := g.auxiliaryOrigin(req, aux, &branch{}); got != "low" {
		t.Fatal(got)
	}
	if got := g.auxiliaryOrigin(req, aux, &branch{Current: "high"}); got != "" {
		t.Fatal("replaced established origin")
	}
	for _, kind := range []string{"server_tool_use", "mcp_tool_result", "container_upload"} {
		mixed := req
		mixed.ProtectionReasons = []string{"thinking", kind}
		if got := g.auxiliaryOrigin(mixed, aux, &branch{}); got != "" {
			t.Fatal("unsupported server state", kind)
		}
	}
	aux.RunID = "unrelated"
	if got := g.auxiliaryOrigin(req, aux, &branch{}); got != "" {
		t.Fatal("stale gateway")
	}
	aux.RunID = r.RunID
	r.ID = "other"
	r.Model = g.Config.High.Model
	r.Actual = "high"
	if err := s.Save(r); err != nil {
		t.Fatal(err)
	}
	if got := g.auxiliaryOrigin(req, aux, &branch{}); got != "" {
		t.Fatal("ambiguous origin")
	}
}

func TestLongSessionAuxiliaryUsesProvenWorkerOnly(t *testing.T) {
	for _, role := range []string{"executor", "reviewer"} {
		g, s, _ := lookupFixture(t)
		g.Config.Cooperation.MaxExecutorRequests = 2
		g.Config.Classifier.Enabled = false
		model, tier := ExecutorModel, "low"
		if role == "reviewer" {
			model, tier = ReviewerModel, "high"
		}
		coopHook(t, g, "session", "task", "w", role, "SubagentStart", "")
		aux := func(session, prompt, worker string, want int) {
			r := request(`{"model":"router-auto","max_tokens":100,"messages":[{"role":"user","content":"start"},{"role":"assistant","content":[{"type":"thinking","signature":"sig","thinking":"prior"}]},{"role":"user","content":"progress"}]}`)
			r.Header.Set("x-claude-code-request-class", "auxiliary")
			r.Header.Set("x-claude-code-session-id", session)
			r.Header.Set("x-claude-code-prompt-id", prompt)
			r.Header.Set("x-claude-code-agent-id", worker)
			coopSend(t, g, r, want)
		}
		aux("session", "task", "w", 409)
		coopSend(t, g, coopRequest(model, "执行", "w"), 200)
		aux("session", "other", "w", 409)
		aux("other", "task", "w", 409)
		aux("session", "task", "other", 409)
		for range 3 {
			aux("session", "task", "w", 200)
		}
		records, err := s.Records(1)
		if err != nil || len(records) != 1 || records[0].Actual != tier || records[0].Cooperation != nil || records[0].AuxiliaryOrigin != tier {
			t.Fatal(records, err)
		}
		limits := &g.Config.Low.ContextTokens
		if tier == "high" {
			limits = &g.Config.High.ContextTokens
		}
		previous := *limits
		*limits = 101
		aux("session", "task", "w", 400)
		*limits = previous
		records, err = s.Records(1)
		if err != nil || len(records) != 1 || records[0].Error != "selected_model_context_limit" || records[0].Actual != "" {
			t.Fatal("auxiliary request exceeded its own limit", records, err)
		}
		coopSend(t, g, coopRequest(model, "继续", "w"), 200)
		coopHook(t, g, "session", "task", "w", role, "SubagentStop", "")
		aux("session", "task", "w", 409)
		coopHook(t, g, "session", "task", "w", role, "SubagentStart", "")
		aux("session", "task", "w", 409)
	}
}
