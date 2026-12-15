package router

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReviewerHandbackContinuesOriginalTask(t *testing.T) {
	const agent = "reviewer-1"
	const report = reviewerHandbackPrefix + agent + "\">\n[Subagent hand-back] Report follows:\n  synthetic private evidence\n</agent-message>\n\n" + reviewerHandbackTrailer
	for _, tc := range []struct {
		name        string
		frame       string
		stopFirst   bool
		stopSession string
		linked      bool
	}{
		{"stop-first", report, true, "session", true},
		{"request-first", report, false, "session", true},
		{"human-input", report + "\n新问题", true, "session", false},
		{"foreign-stop", report, false, "other-session", false},
		{"report-only", report, false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Classifier.Enabled = false
			g.Config.StoreTaskSummaries = true
			coopSend(t, g, coopRequest(CoordinatorModel, "核对原问题", ""), 200)
			coopHook(t, g, "session", "task", agent, "reviewer", "SubagentStart", "")
			coopSend(t, g, coopRequest(ReviewerModel, "复核结果", agent), 200)
			stop := func() {
				if tc.stopSession != "" {
					coopHook(t, g, tc.stopSession, "handback", agent, "reviewer", "SubagentStop",
						`{"status":"changes_required","findings":["private evidence"]}`)
				}
			}
			if tc.stopFirst {
				stop()
			}
			body := fmt.Sprintf(`{"model":%q,"max_tokens":100,"messages":[
				{"role":"user","content":"核对原问题"},{"role":"assistant","content":"等待复核"},
				{"role":"user","content":[{"type":"text","text":%q},
				{"type":"text","text":"<system-reminder>Tool metadata</system-reminder>"}]}]}`, CoordinatorModel, tc.frame)
			req := request(body)
			req.Header.Set("x-claude-code-prompt-id", "handback")
			coopSend(t, g, req, 200)
			if !tc.stopFirst {
				stop()
			}
			stop() // late duplicate delivery must not add an extra reviewer

			var rows RecordPage
			getPage(t, g, "/api/task-records?session_id=session&prompt_id=task", &rows)
			var tasks TaskPage
			getPage(t, g, "/api/tasks", &tasks)
			if !tc.linked {
				if rows.Total != 2 || tasks.Pagination.Total != 2 {
					t.Fatal("unverified request was merged", rows.Total, tasks.Pagination.Total)
				}
				return
			}
			if rows.Total != 3 || tasks.Pagination.Total != 1 || tasks.Tasks[0].ContinuationCount != 1 {
				t.Fatal("the answer must appear under the original question", rows.Total, tasks)
			}
			task := tasks.Tasks[0]
			runs := task.CooperationRuns
			if task.Label == nil || task.Label.Title != "核对原问题" || len(runs) != 1 ||
				runs[0].Status != "changes_required" || runs[0].ChangesRequired != 1 || runs[0].ToolUseID != "" {
				t.Fatal("reviewer stop lost its original owner or granted delivery", task)
			}
			var alias RecordPage
			getPage(t, g, "/api/task-records?session_id=session&prompt_id=handback", &alias)
			if alias.Total != rows.Total || alias.Records[2].Prompt != "handback" || alias.Records[2].RootPrompt != "task" {
				t.Fatal("lost the original request ID or its verified root", alias)
			}
			next := coopRequest(CoordinatorModel, "继续统筹", "")
			next.Header.Set("x-claude-code-prompt-id", "handback")
			coopSend(t, g, next, 200)
			getPage(t, g, "/api/task-records?session_id=session&prompt_id=task", &rows)
			last := rows.Records[len(rows.Records)-1]
			if rows.Total != 4 || last.Cooperation.Followup != "changes_required" || last.Actual != "high" {
				t.Fatal("later requests must see the original review outcome", last)
			}
			r, err := s.cooperationRun("session", "", agent)
			if err != nil || r == nil || r.Prompt != "task" {
				t.Fatal("the reviewer should have a single persisted owner", r, err)
			}
		})
	}
}

func TestTaskUnassignedBackgroundScope(t *testing.T) {
	g, s, calls := lookupFixture(t)
	when := time.Now().UTC()
	add := func(id, session, prompt, kind, class, parent string) {
		t.Helper()
		if err := s.Save(Record{ID: id, ParentID: parent, Session: session, Prompt: prompt, Kind: kind, Class: class, Started: when}); err != nil {
			t.Fatal(err)
		}
	}
	add("question", "session", "task", "inference", "main", "")
	add("linked", "session", "task", "inference", "auxiliary", "")
	add("background", "session", "", "inference", "auxiliary", "")
	add("background-classifier", "session", "", "classifier", "router_classifier", "background")
	add("other-session", "other", "", "inference", "auxiliary", "")
	add("other-parent", "session", "", "classifier", "router_classifier", "other-session")
	add("unassigned-main", "session", "", "inference", "main", "")
	add("main-classifier", "session", "", "classifier", "router_classifier", "unassigned-main")
	add("orphan-classifier", "session", "", "classifier", "router_classifier", "")

	const path = "/api/task-records?session_id=session&prompt_id=task"
	var scoped RecordPage
	getPage(t, g, path+"&scope=session_background", &scoped)
	if scoped.Total != 2 || scoped.Records[0].ID != "background-classifier" || scoped.Records[1].ID != "background" {
		t.Fatal(scoped)
	}
	getPage(t, g, path, &scoped)
	if scoped.Total != 2 || scoped.Records[0].ID != "linked" || scoped.Records[1].ID != "question" {
		t.Fatal(scoped)
	}
	var tasks TaskPage
	getPage(t, g, "/api/tasks", &tasks)
	if tasks.Pagination.Total != 1 || tasks.Tasks[0].Requests != 2 || calls.Load() != 0 {
		t.Fatal("reading session background must not affect task accounting", tasks)
	}
	req, err := http.NewRequest("GET", "http://localhost"+path+"&scope=all", nil)
	if err != nil {
		t.Fatal(err)
	}
	coopSend(t, g, req, 400)
}

func TestReviewerHandbackFrame(t *testing.T) {
	report := reviewerHandbackPrefix + "fixture\">\n[Subagent hand-back] Report follows:\n  evidence\n</agent-message>"
	for _, tc := range []struct {
		content any
		want    string
	}{
		{report, "fixture"},
		{report + "\nraw text", ""},
		{[]map[string]any{{"type": "text", "text": report}, {"type": "text", "text": "a new question"}}, ""},
		{[]map[string]any{{"type": "text", "text": report}, {"type": "image"}}, ""},
	} {
		body, err := json.Marshal(map[string]any{"model": CoordinatorModel, "messages": []map[string]any{{"role": "user", "content": tc.content}}})
		if err != nil {
			t.Fatal(err)
		}
		r, err := ParseRequest(body)
		if err != nil || r.ReviewerHandback != tc.want {
			t.Fatal("wrong handback candidate", r.ReviewerHandback, tc.want, err)
		}
	}
}

func TestHandbackEvidenceOrderAndDescendants(t *testing.T) {
	for _, order := range []string{"msf", "smf", "fms", "fsm", "mfs", "sfm"} {
		t.Run(order, func(t *testing.T) {
			_, s, _ := lookupFixture(t)
			const session, agent = "session", "reviewer-1"
			orig := Record{ID: "origin", Session: session, Prompt: "original", Class: "main", Kind: "inference", Started: time.Now()}
			save := func(r Record) {
				t.Helper()
				if err := s.Save(r); err != nil {
					t.Fatal(err)
				}
			}
			hook := func(prompt, event, status string) {
				t.Helper()
				if err := s.saveCooperationEvent(CooperationRun{Session: session, Prompt: prompt, Agent: agent, Role: "reviewer", Status: status}, event); err != nil {
					t.Fatal(err)
				}
			}
			save(orig)
			hook("original", "SubagentStart", "running")
			worker := Record{ID: "worker", Kind: "inference", Class: "subagent", Agent: agent, Session: session, Prompt: "original", Actual: "high", Started: time.Now(), Cooperation: &CooperationTrace{Role: "reviewer"}}
			save(worker)
			child := Record{ID: "handback-main", Kind: "inference", Class: "main", Session: session, Prompt: "handback", ReviewerHandback: agent, Started: time.Now(), Cooperation: &CooperationTrace{Role: "coordinator"}}
			for _, event := range order {
				switch event {
				case 'm':
					if err := s.startRequest(child, nil); err != nil {
						t.Fatal(err)
					}
					// A later tool wake-up can already point at the provisional question.
					if err := s.bindDelegationTool(child, "job", "Bash"); err != nil {
						t.Fatal(err)
					}
					next := Record{ID: "wake", Kind: "inference", Class: "main", Session: session, Prompt: "wake"}
					if err := s.startRequest(next, []string{"job"}); err != nil {
						t.Fatal(err)
					}
				case 's':
					hook("handback", "SubagentStop", "changes_required")
				case 'f':
					worker.HTTPStatus = 200
					worker.Complete = true
					save(worker)
				}
			}
			hook("handback", "SubagentStop", "changes_required")
			for _, prompt := range []string{"handback", "wake", "original"} {
				root, err := s.existingTaskPrompt(session, prompt)
				if err != nil || root != "original" {
					t.Errorf("%s resolved to %q: %v", prompt, root, err)
				}
			}
			runs, err := s.cooperationRuns()
			if err != nil || len(runs) != 1 || runs[0].ChangesRequired != 1 || runs[0].Status != "changes_required" {
				t.Fatalf("runs=%+v err=%v", runs, err)
			}
		})
	}
}

func TestHandbackWithIndependentStartMustStaySeparate(t *testing.T) {
	g, s, _ := lookupFixture(t)
	coopSend(t, g, coopRequest(CoordinatorModel, "原问题", ""), 200)
	coopHook(t, g, "session", "task", "worker", "reviewer", "SubagentStart", "")
	coopSend(t, g, coopRequest(ReviewerModel, "复核结果", "worker"), 200)
	coopHook(t, g, "session", "child", "worker", "reviewer", "SubagentStart", "")
	coopHook(t, g, "session", "child", "worker", "reviewer", "SubagentStop", `{"status":"passed"}`)
	frame := reviewerHandbackPrefix + "worker\">\n[Subagent hand-back] Report follows:\n  sample\n</agent-message>"
	r := coopRequest(CoordinatorModel, frame, "")
	r.Header.Set("x-claude-code-prompt-id", "child")
	coopSend(t, g, r, 200)
	root, err := s.existingTaskPrompt("session", "child")
	if err != nil || root != "child" {
		t.Fatal("independently started reviewer got merged", root, err)
	}
}

func TestFirstHandbackDecisionReadsVerifiedOwnerAndSibling(t *testing.T) {
	g, s, _ := lookupFixture(t)
	coopSend(t, g, coopRequest(CoordinatorModel, "原问题", ""), 200)
	coopHook(t, g, "session", "task", "review", "reviewer", "SubagentStart", "")
	coopSend(t, g, coopRequest(ReviewerModel, "复核结果", "review"), 200)
	coopHook(t, g, "session", "task", "sibling", "executor", "SubagentStart", "")
	coopHook(t, g, "session", "child", "review", "reviewer", "SubagentStop", `{"status":"changes_required"}`)
	frame := reviewerHandbackPrefix + "review\">\n[Subagent hand-back] Result:\n  fixture\n</agent-message>"
	r := coopRequest(CoordinatorModel, frame, "")
	r.Header.Set("x-claude-code-prompt-id", "child")
	w := coopSend(t, g, r, 200)
	rows, err := s.TaskRecords("session", "task", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == w.Header().Get("X-Router-Request-Id") {
			if row.Cooperation.Followup != "running" {
				t.Fatal("first dispatch missed original sibling", row.Cooperation)
			}
			return
		}
	}
	t.Fatal("handback missing from original task")
}

func TestHandbackDoesNotUseReportAsUserTask(t *testing.T) {
	const frame = reviewerHandbackPrefix + "a\">\n[Subagent hand-back] Result:\n  private report text\n</agent-message>\n\n" + reviewerHandbackTrailer
	for _, tc := range []struct {
		content         any
		candidate, text string
	}{
		{frame, "a", ""},
		{strings.ReplaceAll(frame, "\n", "\r\n"), "a", ""},
		{frame + "\n请整理成表格", "", "请整理成表格"},
		{[]map[string]string{{"type": "text", "text": frame}, {"type": "text", "text": "请检查结论"}}, "", "请检查结论"},
	} {
		raw, err := json.Marshal(map[string]any{"model": CoordinatorModel, "messages": []map[string]any{{"role": "user", "content": tc.content}}})
		if err != nil {
			t.Fatal(err)
		}
		r, err := ParseRequest(raw)
		if err != nil || r.ReviewerHandback != tc.candidate || r.CurrentUserText != tc.text || strings.Contains(r.RecentText, "private report text") {
			t.Fatal(r.ReviewerHandback, r.CurrentUserText, err)
		}
	}
}

func TestAmbiguousReviewerOriginsDoNotMerge(t *testing.T) {
	g, s, _ := lookupFixture(t)
	for _, prompt := range []string{"one", "two"} {
		main := coopRequest(CoordinatorModel, "原问题", "")
		main.Header.Set("x-claude-code-prompt-id", prompt)
		coopSend(t, g, main, 200)
		coopHook(t, g, "session", prompt, "shared", "reviewer", "SubagentStart", "")
		r := coopRequest(ReviewerModel, "复核结果", "shared")
		r.Header.Set("x-claude-code-prompt-id", prompt)
		coopSend(t, g, r, 200)
	}
	coopHook(t, g, "session", "child", "shared", "reviewer", "SubagentStop", `{"status":"passed"}`)
	frame := reviewerHandbackPrefix + "shared\">\n[Subagent hand-back] Result:\n  fixture\n</agent-message>"
	main := coopRequest(CoordinatorModel, frame, "")
	main.Header.Set("x-claude-code-prompt-id", "child")
	coopSend(t, g, main, 200)
	root, err := s.existingTaskPrompt("session", "child")
	if err != nil || root != "child" {
		t.Fatal(root, err)
	}
}

func TestReviewerAttributionUpgradePreservesExistingTasks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, prompt := range []string{"original", "old-wakeup"} {
		if err := s.Save(Record{ID: prompt, Session: "s", Prompt: prompt, Kind: "inference", Class: "main", Started: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.db.Exec("DROP TABLE reviewer_handbacks; PRAGMA user_version=7"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version, count int
	if err = s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 10 {
		t.Fatal(version, err)
	}
	if err = s.db.QueryRow("SELECT COUNT(*) FROM reviewer_handbacks").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	for _, prompt := range []string{"original", "old-wakeup"} {
		root, err := s.existingTaskPrompt("s", prompt)
		if root != prompt || err != nil {
			t.Fatal(root, err)
		}
	}
}

func TestHandbackResumedReviewerNeedsCurrentAttemptEvidence(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		g, s, _ := lookupFixture(t)
		coopSend(t, g, coopRequest(CoordinatorModel, "原问题", ""), 200)
		coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "")
		coopSend(t, g, coopRequest(ReviewerModel, "首次复核", "r"), 200)
		coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStop", `{"status":"changes_required"}`)
		coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "")
		if fresh {
			coopSend(t, g, coopRequest(ReviewerModel, "第二次复核", "r"), 200)
		}
		coopHook(t, g, "session", "child", "r", "reviewer", "SubagentStop", `{"status":"passed"}`)
		r := coopRequest(CoordinatorModel, reviewerHandbackPrefix+"r\">\n[Subagent hand-back] Result:\n  fixture\n</agent-message>", "")
		r.Header.Set("x-claude-code-prompt-id", "child")
		coopSend(t, g, r, 200)
		root, err := s.existingTaskPrompt("session", "child")
		if err != nil || (root == "task") != fresh {
			t.Fatal(fresh, root, err)
		}
	}
}

// A hand-back whose owner is not verified yet (the request can come before the
// Stop hook, or the origin can be ambiguous) is still the coordinator acting on
// delegated work. It must not be routed by the previous question's wording.
func TestUnverifiedHandbackStillRoutesAsCoordination(t *testing.T) {
	const frame = reviewerHandbackPrefix + "shared\">\n[Subagent hand-back] Result:\n  fixture\n</agent-message>"
	for _, ambiguous := range []bool{false, true} {
		g, s, _ := lookupFixture(t)
		g.Config.Classifier.Enabled = false
		prompts := []string{"one"}
		if ambiguous {
			prompts = append(prompts, "two")
		}
		for _, prompt := range prompts {
			main := coopRequest(CoordinatorModel, "整理注释", "")
			main.Header.Set("x-claude-code-prompt-id", prompt)
			coopSend(t, g, main, 200)
			coopHook(t, g, "session", prompt, "shared", "reviewer", "SubagentStart", "")
			r := coopRequest(ReviewerModel, "复核结果", "shared")
			r.Header.Set("x-claude-code-prompt-id", prompt)
			coopSend(t, g, r, 200)
		}
		if ambiguous {
			coopHook(t, g, "session", "child", "shared", "reviewer", "SubagentStop", `{"status":"changes_required"}`)
		}
		body := fmt.Sprintf(`{"model":%q,"max_tokens":100,"messages":[{"role":"user","content":"整理注释"},
			{"role":"assistant","content":"等待复核"},{"role":"user","content":%q}]}`, CoordinatorModel, frame)
		req := request(body)
		req.Header.Set("x-claude-code-prompt-id", "child")
		id := coopSend(t, g, req, 200).Header().Get("X-Router-Request-Id")
		rows, err := s.TaskRecords("session", "child", 10)
		if err != nil {
			t.Fatal(err)
		}
		var rec *Record
		for i := range rows {
			if rows[i].ID == id {
				rec = &rows[i]
			}
		}
		if rec == nil || rec.Actual != "high" {
			t.Fatal("unverified hand-back routed by the previous question", ambiguous, rec)
		}
		// The unverified Stop is still delegation evidence for this prompt.
		if ambiguous && (rec.Cooperation.DelegationObserved == nil || !*rec.Cooperation.DelegationObserved || rec.Cooperation.Followup != "changes_required") {
			t.Fatal("pending reviewer verdict hidden from the coordinator", rec.Cooperation)
		}
	}
}

// An older hand-back that can never be verified must not block a later one.
func TestStaleHandbackDoesNotBlockLaterOne(t *testing.T) {
	g, s, _ := lookupFixture(t)
	handback := func(prompt string) {
		coopHook(t, g, "session", prompt, "r", "reviewer", "SubagentStop", `{"status":"passed"}`)
		r := coopRequest(CoordinatorModel, reviewerHandbackPrefix+"r\">\n[Subagent hand-back] Result:\n  fixture\n</agent-message>", "")
		r.Header.Set("x-claude-code-prompt-id", prompt)
		coopSend(t, g, r, 200)
	}
	coopSend(t, g, coopRequest(CoordinatorModel, "原问题", ""), 200)
	coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "")
	coopSend(t, g, coopRequest(ReviewerModel, "首次复核", "r"), 200)
	coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStop", `{"status":"changes_required"}`)
	coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "")
	handback("stale") // the resumed attempt made no request yet: stays unverified
	coopSend(t, g, coopRequest(ReviewerModel, "第二次复核", "r"), 200)
	handback("later")
	if root, err := s.existingTaskPrompt("session", "stale"); err != nil || root != "stale" {
		t.Fatal("unverified hand-back merged", root, err)
	}
	if root, err := s.existingTaskPrompt("session", "later"); err != nil || root != "task" {
		t.Fatal("a stale pending hand-back blocked a verifiable one", root, err)
	}
}

// Attribution is bookkeeping on top of the write that triggered it. Its
// failure must not discard the reviewer's final usage record.
func TestHandbackAttributionFailureKeepsReviewerRecord(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.db.Exec("DROP TABLE reviewer_handbacks"); err != nil {
		t.Fatal(err)
	}
	defer log.SetOutput(log.Writer())
	log.SetOutput(io.Discard)
	rec := Record{ID: "final", Kind: "inference", Session: "s", Prompt: "task", Agent: "r", Class: "subagent", Started: time.Now(),
		Cooperation: &CooperationTrace{Role: "reviewer"}, Actual: "high", HTTPStatus: 200, Complete: true, CostStatus: "usage_calculated"}
	if err = s.Save(rec); err != nil {
		t.Fatal("attribution failure rejected the record", err)
	}
	rows, err := s.Records(10)
	if err != nil || len(rows) != 1 || rows[0].CostStatus != "usage_calculated" {
		t.Fatal("reviewer usage record lost", rows, err)
	}
}

const pendingFixtureFrame = reviewerHandbackPrefix + "r\">\n[Subagent hand-back] Result:\n  synthetic report\n</agent-message>"

func sendHandbackTurn(t *testing.T, g *Gateway, s *Store, prompt, body string) Record {
	t.Helper()
	req := request(body)
	req.Header.Set("x-claude-code-prompt-id", prompt)
	id := coopSend(t, g, req, 200).Header().Get("X-Router-Request-Id")
	rows, err := s.TaskRecords("session", prompt, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	t.Fatal("missing inference", id)
	return Record{}
}

func TestHandbackFrameRoutesAsCoordinationAcrossHookOrder(t *testing.T) {
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"整理注释"},{"role":"assistant","content":"等待子代理"},{"role":"user","content":%q}]}`, CoordinatorModel, pendingFixtureFrame)
	for _, tc := range []struct {
		role, model, report string
	}{
		{"executor", ExecutorModel, `{"status":"completed"}`},
		{"reviewer", ReviewerModel, `{"status":"passed"}`},
	} {
		for _, stopPrompt := range []string{"task", "child"} {
			for _, order := range []string{"frame-first", "stop-first"} {
				t.Run(tc.role+"/"+stopPrompt+"/"+order, func(t *testing.T) {
					g, s, _ := lookupFixture(t)
					g.Config.Classifier.Enabled = false
					coopSend(t, g, coopRequest(CoordinatorModel, "整理注释", ""), 200)
					coopHook(t, g, "session", "task", "r", tc.role, "SubagentStart", "")
					coopSend(t, g, coopRequest(tc.model, "处理", "r"), 200)
					stop := func() { coopHook(t, g, "session", stopPrompt, "r", tc.role, "SubagentStop", tc.report) }
					if order == "stop-first" {
						stop()
					}
					rec := sendHandbackTurn(t, g, s, "child", body)
					if order == "frame-first" {
						stop()
					}
					if rec.Decision.Recommended != "high" || rec.Actual != "high" {
						t.Fatalf("hand-back recommended %s, dispatched %s, reasons %v", rec.Decision.Recommended, rec.Actual, rec.Decision.Reasons)
					}
				})
			}
		}
	}
}

func TestPendingCoordinationAcrossToolRounds(t *testing.T) {
	for _, signed := range []bool{false, true} {
		g, s, _ := lookupFixture(t)
		coopSend(t, g, coopRequest(CoordinatorModel, "整理注释", ""), 200)
		coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "")
		coopSend(t, g, coopRequest(ReviewerModel, "复核", "r"), 200)
		assistant := `"等待复核"`
		want := "high"
		if signed {
			assistant = `[{"type":"thinking","thinking":"fixture","signature":"flash-signature"},{"type":"text","text":"等待复核"}]`
			want = "low"
		}
		base := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"整理注释"},{"role":"assistant","content":%s},{"role":"user","content":%q}`, CoordinatorModel, assistant, pendingFixtureFrame)
		const toolRound = `,{"role":"assistant","content":[{"type":"tool_use","name":"Read","id":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"read","content":"done"}]}]}`
		for _, tail := range []string{`]}`, toolRound} {
			r := sendHandbackTurn(t, g, s, "child", base+tail)
			if r.Decision.Recommended != "high" || r.Actual != want {
				t.Fatal(signed, r.Decision, r.Actual)
			}
		}
		if signed {
			auto := sendHandbackTurn(t, g, s, "child", base+`,{"role":"assistant","content":"done"},{"role":"user","content":"Stop hook feedback: 分析并发架构"}]}`)
			if auto.Actual != "low" {
				t.Fatal("automatic feedback released signed history", auto.Decision)
			}
		}
		coopHook(t, g, "session", "child", "r", "reviewer", "SubagentStop", `{"status":"changes_required"}`)
		r := sendHandbackTurn(t, g, s, "child", base+toolRound)
		if r.Actual != want || r.Cooperation.Followup != "changes_required" {
			t.Fatal("verified review changed compatible path", r)
		}
		if signed {
			fresh := sendHandbackTurn(t, g, s, "child", base+`,{"role":"assistant","content":"done"},{"role":"user","content":"分析并发架构"}]}`)
			if fresh.Actual != "high" {
				t.Fatal("explicit new complexity lost", fresh.Decision)
			}
		}
	}
}

func TestCompetingHandbacksWaitInEitherOrder(t *testing.T) {
	// Include complete evidence all at once, as well as a missing frame or
	// Stop: already-observed rivals cannot be decided by packet arrival order.
	for _, order := range []string{"aAbBf", "bBaAf", "fabAB", "fabBA", "fABab", "fBAba"} {
		t.Run(order, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			coopSend(t, g, coopRequest(CoordinatorModel, "原问题", ""), 200)
			coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "")
			w := Record{ID: "review", Kind: "inference", Class: "subagent", Session: "session", Prompt: "task", Agent: "r", Actual: "high", Started: time.Now(), Cooperation: &CooperationTrace{Role: "reviewer"}}
			if err := s.Save(w); err != nil {
				t.Fatal(err)
			}
			for _, event := range order {
				switch event {
				case 'a', 'b':
					r := coopRequest(CoordinatorModel, pendingFixtureFrame, "")
					r.Header.Set("x-claude-code-prompt-id", string(event))
					coopSend(t, g, r, 200)
				case 'A':
					coopHook(t, g, "session", "a", "r", "reviewer", "SubagentStop", `{"status":"passed"}`)
				case 'B':
					coopHook(t, g, "session", "b", "r", "reviewer", "SubagentStop", `{"status":"changes_required"}`)
				case 'f':
					w.HTTPStatus = 200
					w.Complete = true
					if err := s.Save(w); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, p := range []string{"a", "b"} {
				root, err := s.existingTaskPrompt("session", p)
				if err != nil || root != p {
					t.Fatal("conflicting child merged", p, root, err)
				}
			}
			run, err := s.cooperationRun("session", "task", "r")
			if err != nil || run == nil || run.Status != "running" || run.ChangesRequired != 0 {
				t.Fatal(run, err)
			}
		})
	}
}

func TestAttributionOutagePreservesInferenceAndStopAndRetries(t *testing.T) {
	g, s, _ := lookupFixture(t)
	coopSend(t, g, coopRequest(CoordinatorModel, "原问题", ""), 200)
	coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "")
	coopSend(t, g, coopRequest(ReviewerModel, "复核", "r"), 200)
	if _, err := s.db.Exec("ALTER TABLE reviewer_handbacks RENAME TO unavailable_handbacks"); err != nil {
		t.Fatal(err)
	}
	r := sendHandbackTurn(t, g, s, "child", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, CoordinatorModel, pendingFixtureFrame))
	if !r.Complete || r.HTTPStatus != 200 || r.Actual != "high" {
		t.Fatal("primary inference not saved", r)
	}
	stop := func() {
		coopHook(t, g, "session", "child", "r", "reviewer", "SubagentStop", `{"status":"changes_required"}`)
	}
	stop()
	child, err := s.cooperationRun("session", "child", "r")
	if err != nil || child == nil || child.ChangesRequired != 1 {
		t.Fatal(child, err)
	}
	if _, err = s.db.Exec("ALTER TABLE unavailable_handbacks RENAME TO reviewer_handbacks"); err != nil {
		t.Fatal(err)
	}
	// Fail a merge after its first writes. Retrying the same terminal event
	// must retain its original timestamp and apply the verdict exactly once.
	if _, err = s.db.Exec("CREATE TRIGGER fail_merge BEFORE INSERT ON task_continuations BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	stop()
	if root, err := s.existingTaskPrompt("session", "child"); err != nil || root != "child" {
		t.Fatal(root, err)
	}
	if _, err = s.db.Exec("DROP TRIGGER fail_merge"); err != nil {
		t.Fatal(err)
	}
	stop()
	stop()
	if root, err := s.existingTaskPrompt("session", "child"); err != nil || root != "task" {
		t.Fatal(root, err)
	}
	runs, err := s.cooperationRuns()
	if err != nil || len(runs) != 1 || runs[0].Status != "changes_required" || runs[0].ChangesRequired != 1 || !runs[0].Updated.Equal(child.Updated) {
		t.Fatal(runs, err)
	}
}

// Only a reviewer hand-back that can still be verified holds its prompt on the
// pending route. A frame from another worker, or one whose evidence never came
// within the window, must let later rounds route normally.
func TestUnverifiableHandbackDoesNotPinItsPrompt(t *testing.T) {
	const frame = reviewerHandbackPrefix + "w\">\n[Subagent hand-back] Result:\n  fixture\n</agent-message>"
	for _, tc := range []struct {
		name, role string
		age        time.Duration
		pinned     bool
	}{
		{"reviewer awaiting its Stop", "reviewer", 0, true},
		{"reviewer evidence never came", "reviewer", pendingHandbackWindow + time.Minute, false},
		{"executor frame cannot verify", "executor", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Classifier.Enabled = false
			model := ReviewerModel
			if tc.role == "executor" {
				model = ExecutorModel
			}
			coopSend(t, g, coopRequest(CoordinatorModel, "原问题", ""), 200)
			coopHook(t, g, "session", "task", "w", tc.role, "SubagentStart", "")
			coopSend(t, g, coopRequest(model, "处理", "w"), 200)
			first := coopRequest(CoordinatorModel, frame, "") // its Stop hook never arrives
			first.Header.Set("x-claude-code-prompt-id", "child")
			coopSend(t, g, first, 200)
			if tc.age > 0 {
				if _, err := s.db.Exec("UPDATE records SET started=? WHERE session='session' AND prompt='child'",
					time.Now().Add(-tc.age).UTC().Format(time.RFC3339Nano)); err != nil {
					t.Fatal(err)
				}
			}
			body := fmt.Sprintf(`{"model":%q,"max_tokens":100,"messages":[{"role":"user","content":%q},
				{"role":"assistant","content":"处理中"},{"role":"user","content":"整理注释"}]}`, CoordinatorModel, frame)
			later := request(body)
			later.Header.Set("x-claude-code-prompt-id", "child")
			id := coopSend(t, g, later, 200).Header().Get("X-Router-Request-Id")
			rows, err := s.TaskRecords("session", "child", 10)
			if err != nil {
				t.Fatal(err)
			}
			for _, rec := range rows {
				if rec.ID == id {
					if pinned := rec.Decision.Reasons[0] == "reviewer_handback_coordination"; pinned != tc.pinned {
						t.Fatal("pending route", pinned, rec.Decision.Reasons)
					}
					return
				}
			}
			t.Fatal("later request missing")
		})
	}
}

// A pending hand-back keeps coordination on high, but a verified cheap
// delivery step for this tool round still applies.
func TestVerifiedDeliveryStillAppliesWhileHandbackPending(t *testing.T) {
	r := Request{CooperationRole: "coordinator", CooperationDelegated: true, PendingHandback: true, CooperationFollowup: formatResults}
	if tier, reason, _ := Rule(r); tier != "low" || reason != "cooperation_"+formatResults {
		t.Fatal(tier, reason)
	}
	r.CooperationFollowup = "judgment"
	r.HasHistory, r.Protected, r.ProtectHandbackHistory = true, true, true
	r.ProtectionReasons = []string{"thinking"}
	r.ExecutorReturned, r.LocalWorkerReturned = true, true
	if reason := historyOverrideReason(testConfig(), r); reason != "cooperation_coordination_overrides_thinking" {
		t.Fatal(reason)
	}

}

// Another inference or an idempotently redelivered Start is not proof of a
// separate attempt. An observed Stop/Start boundary is covered by the stale
// and resumed reviewer tests above.
func TestLostStopWithNoProvenResumeLeavesBothHandbacksPending(t *testing.T) {
	g, s, _ := lookupFixture(t)
	frame := func(prompt string) {
		r := coopRequest(CoordinatorModel, reviewerHandbackPrefix+"r\">\n[Subagent hand-back] Result:\n  fixture\n</agent-message>", "")
		r.Header.Set("x-claude-code-prompt-id", prompt)
		coopSend(t, g, r, 200)
	}
	coopSend(t, g, coopRequest(CoordinatorModel, "原问题", ""), 200)
	coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "")
	coopSend(t, g, coopRequest(ReviewerModel, "首次复核", "r"), 200)
	frame("lost")                                                           // this frame has no Stop
	coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "") // ignored: the run still looks running
	coopSend(t, g, coopRequest(ReviewerModel, "第二次复核", "r"), 200)
	coopHook(t, g, "session", "later", "r", "reviewer", "SubagentStop", `{"status":"passed"}`)
	frame("later")
	if root, err := s.existingTaskPrompt("session", "lost"); err != nil || root != "lost" {
		t.Fatal("unverified hand-back merged", root, err)
	}
	if root, err := s.existingTaskPrompt("session", "later"); err != nil || root != "later" {
		t.Fatal("a second inference alone consumed a conflicting hand-back", root, err)
	}
}

// Only the matched foreground receipt of work delegated under this child
// prompt can return it to ordinary coordination. Start, Stop and other calls
// in the same prompt cannot release a locked parent's history.
func TestNewDelegationInVerifiedHandbackFollowsOrdinaryPolicy(t *testing.T) {
	g, s, _ := lookupFixture(t)
	g.Config.Classifier.Enabled = false
	coopSend(t, g, coopRequest(CoordinatorModel, "整理注释", ""), 200)
	coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "")
	coopSend(t, g, coopRequest(ReviewerModel, "复核结果", "r"), 200)
	coopHook(t, g, "session", "child", "r", "reviewer", "SubagentStop", `{"status":"passed"}`)
	const signed = `{"role":"assistant","content":[{"type":"thinking","signature":"flash-signature","thinking":"fixture"},{"type":"text","text":"处理中"}]}`
	base := fmt.Sprintf(`{"model":%q,"max_tokens":100,"messages":[{"role":"user","content":"整理注释"},%s,{"role":"user","content":%q}`, CoordinatorModel, signed, pendingFixtureFrame)
	check := func(tail, want string) {
		t.Helper()
		rec := sendHandbackTurn(t, g, s, "child", base+tail+`]}`)
		if rec.Actual != want {
			t.Fatal(tail, rec.Actual, rec.Decision.Reasons)
		}
	}
	const read = `,{"role":"assistant","content":[{"type":"tool_use","name":"Read","id":"read1"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"read1","content":"ok"}]}`
	const receipt = `,{"role":"assistant","content":[{"type":"tool_use","name":"Agent","id":"call2"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call2","content":"ok"}]}`
	check("", "low")
	coopHook(t, g, "session", "child", "r2", "reviewer", "SubagentStart", "")
	check(read, "low")
	coopHook(t, g, "session", "child", "r2", "reviewer", "SubagentStop", `{"status":"passed"}`)
	check(receipt, "low")
	agentReceiptForPrompt(t, g, "child", "r2", "reviewer", "call2", "judgment")
	check(read, "low")
	check(strings.ReplaceAll(receipt, "call2", "unknown"), "low")
	check(receipt, "high")
}

func TestQueuedConflictingFramesCannotDecideReviewerVerdict(t *testing.T) {
	for _, first := range []string{"a", "b"} {
		g, s, _ := lookupFixture(t)
		coopSend(t, g, coopRequest(CoordinatorModel, "原问题", ""), 200)
		coopHook(t, g, "session", "task", "r", "reviewer", "SubagentStart", "")
		w := Record{ID: "worker", Kind: "inference", Session: "session", Prompt: "task", Agent: "r", Class: "subagent", Started: time.Now(), Actual: "high", Cooperation: &CooperationTrace{Role: "reviewer"}}
		if err := s.Save(w); err != nil {
			t.Fatal(err)
		}
		second := "a"
		if first == "a" {
			second = "b"
		}
		for _, child := range []string{first, second} {
			// Arrived before the worker request, recorded later while waiting on the coordinator branch.
			r := Record{ID: child, Kind: "inference", Class: "main", Session: "session", Prompt: child, Started: w.Started.Add(-time.Second), ReviewerHandback: "r", Cooperation: &CooperationTrace{Role: "coordinator"}}
			if err := s.startRequest(r, nil); err != nil {
				t.Fatal(err)
			}
		}
		coopHook(t, g, "session", "a", "r", "reviewer", "SubagentStop", `{"status":"passed"}`)
		coopHook(t, g, "session", "b", "r", "reviewer", "SubagentStop", `{"status":"changes_required"}`)
		w.HTTPStatus = 200
		w.Complete = true
		if err := s.Save(w); err != nil {
			t.Fatal(err)
		}
		run, err := s.cooperationRun("session", "task", "r")
		if err != nil || run == nil || run.Status != "running" || run.ChangesRequired != 0 {
			t.Fatal(run, err)
		}
		for _, child := range []string{first, second} {
			root, err := s.existingTaskPrompt("session", child)
			if err != nil || root != child {
				t.Fatal(child, root, err)
			}
		}
	}
}

func TestUnmatchedStopExpiryDoesNotUnlockHistory(t *testing.T) {
	for _, tc := range []struct {
		name                string
		signed, allowSwitch bool
	}{{"signed", true, true}, {"locked text", false, false}, {"switchable text", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Policy.AllowTextSwitch = tc.allowSwitch
			// The same agent has two possible origins, so its Stop stays unassigned.
			for _, p := range []string{"one", "two"} {
				r := coopRequest(CoordinatorModel, "整理注释", "")
				r.Header.Set("x-claude-code-prompt-id", p)
				coopSend(t, g, r, 200)
				coopHook(t, g, "session", p, "r", "reviewer", "SubagentStart", "")
				r = coopRequest(ReviewerModel, "复核", "r")
				r.Header.Set("x-claude-code-prompt-id", p)
				coopSend(t, g, r, 200)
			}
			coopHook(t, g, "session", "child", "r", "reviewer", "SubagentStop", `{"status":"changes_required"}`)
			assistant := `"waiting"`
			if tc.signed {
				assistant = `[{"type":"thinking","signature":"flash-fixture","thinking":"fixture"}]`
			}
			base := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"整理注释"},{"role":"assistant","content":%s},{"role":"user","content":%q}`, CoordinatorModel, assistant, pendingFixtureFrame)
			rec := sendHandbackTurn(t, g, s, "child", base+`]}`)
			if rec.Decision.Recommended != "high" {
				t.Fatal(rec.Decision)
			}
			old := time.Now().Add(-pendingHandbackWindow - time.Minute).UTC().Format(time.RFC3339Nano)
			// In the locked text case the Stop arrived much earlier than the
			// frame; its later counterpart must not restart the waiting period.
			if tc.signed || tc.allowSwitch {
				if _, err := s.db.Exec("UPDATE records SET started=? WHERE session='session' AND prompt='child'", old); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.db.Exec("UPDATE cooperation_runs SET payload=json_set(payload,'$.updated_at',?) WHERE session='session' AND prompt='child'", old); err != nil {
				t.Fatal(err)
			}
			rec = sendHandbackTurn(t, g, s, "child", base+`,{"role":"assistant","content":[{"type":"tool_use","id":"read1","name":"Read"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"read1","content":"ok"}]}]}`)
			if rec.Decision.Recommended != "low" || rec.Actual != "low" {
				t.Fatal(rec.Decision, rec.Actual)
			}
			if rec.Decision.SwitchAllowed != (tc.allowSwitch && !tc.signed) {
				t.Fatal("incorrect lock", rec.Decision)
			}
		})
	}
}

func TestHandbackRoleUsesRunAndDispatchInTheSamePrompt(t *testing.T) {
	for _, role := range []string{"reviewer", "executor", "ambiguous"} {
		t.Run(role, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Classifier.Enabled = false
			coopSend(t, g, coopRequest(CoordinatorModel, "整理注释", ""), 200)
			model := ReviewerModel
			if role != "reviewer" {
				coopHook(t, g, "session", "old", "r", "reviewer", "SubagentStart", "")
				if role != "ambiguous" {
					coopHook(t, g, "session", "old", "r", "reviewer", "SubagentStop", `{"status":"passed"}`)
				}
				model = ExecutorModel
				coopHook(t, g, "session", "task", "r", "executor", "SubagentStart", "")
			}
			// The reviewer case has no Start yet. The executor cases reuse the ID under a new prompt.
			coopSend(t, g, coopRequest(model, "处理", "r"), 200)
			base := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"整理注释"},{"role":"assistant","content":"waiting"},{"role":"user","content":%q}`, CoordinatorModel, pendingFixtureFrame)
			sendHandbackTurn(t, g, s, "child", base+`]}`)
			rec := sendHandbackTurn(t, g, s, "child", base+`,{"role":"assistant","content":"处理中"},{"role":"user","content":"整理注释"}]}`)
			if (rec.Actual == "high") != (role == "reviewer") {
				t.Fatal(role, rec.Decision)
			}
		})
	}
}
