package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func parentHistoryRecord(id, tier string) Record {
	return Record{ID: id, RunID: "previous-process", Started: time.Now().UTC(), Session: "session", Prompt: "old",
		Kind: "inference", Class: "main", Actual: tier, Model: testConfig().Provider(tier).Model,
		HTTPStatus: 200, Complete: true, StopReason: "end_turn", CostStatus: "missing_usage"}
}

func saveHistory(t *testing.T, s *Store, r Record) {
	t.Helper()
	if err := s.Save(r); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreMainOriginAfterRestart(t *testing.T) {
	for _, tier := range []string{"high", "low"} {
		t.Run(tier, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ledger.db")
			s, err := OpenStore(path)
			if err != nil {
				t.Fatal(err)
			}
			prior := parentHistoryRecord("original", tier)
			saveHistory(t, s, prior)
			// Upgrades see older records with no endpoint fingerprint. The
			// classifier, background calls and isolated answers never own them.
			for _, kind := range []string{"auxiliary", "classifier", "worker", "isolated", "rejected", "failed", "other-session"} {
				other := parentHistoryRecord(kind, "low")
				if tier == "low" {
					other = parentHistoryRecord(kind, "high")
				}
				switch kind {
				case "auxiliary":
					other.Class = "auxiliary"
				case "classifier":
					other.Kind, other.Class = "classifier", "router_classifier"
				case "worker":
					other.Class, other.Agent = "subagent", "agent"
				case "isolated":
					other.Cooperation = &CooperationTrace{Role: "coordinator", Stage: "direct", TextAnswer: "recap"}
				case "rejected":
					other.Actual, other.Model, other.HTTPStatus, other.Complete, other.Error = "", "", 409, false, "unknown_history_origin"
				case "failed":
					other.HTTPStatus, other.Complete = 502, false
				case "other-session":
					other.Session = "another"
				}
				saveHistory(t, s, other)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenStore(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			c := testConfig()
			c.Classifier.Enabled = false
			g := NewGateway(c, s)
			defer g.Close()
			calls := 0
			g.Client.Transport = lookupTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				raw, _ := io.ReadAll(r.Body)
				if !strings.Contains(string(raw), "flash-signature") || !strings.Contains(string(raw), c.Provider(tier).Model) {
					t.Fatal("wrong provider or history stripped")
				}
				w := httptest.NewRecorder()
				jsonResponse(w, map[string]any{"type": "message", "model": c.Provider(tier).Model, "stop_reason": "end_turn", "content": []any{}})
				return w.Result(), nil
			})
			coopSend(t, g, lockedQuestion("next", "请按更新后的方案开始实施", true), 200)
			got := stepRecord(t, s)
			if got.Actual != tier || got.RestoredTier != tier || got.OriginRequestID != prior.ID ||
				got.Decision.SwitchBlockedReason != "protected_history_requires_same_model" ||
				got.Decision.HighCached != 0 || got.Decision.LowCached != 0 || got.HistoryProviderID == "" {
				t.Fatalf("restored wrong state: %+v", got)
			}
			coopSend(t, g, lockedQuestion("continue", "请继续", true), 200)
			if next := stepRecord(t, s); next.Actual != tier || next.RestoredTier != "" || calls != 2 {
				t.Fatal("warm branch reloaded from storage", next)
			}
		})
	}
}

func TestRestoreMainOriginRejectsUncertainEvidence(t *testing.T) {
	for _, name := range []string{"no history", "cross session", "incomplete", "pending", "pending conflict", "reported model", "other endpoint", "mixed models", "worker", "auxiliary", "no session", "server state", "isolated only", "worker compaction"} {
		t.Run(name, func(t *testing.T) {
			g, s, calls := lookupFixture(t)
			prior := parentHistoryRecord("prior", "high")
			r := lockedQuestion("later", "继续处理", true)
			switch name {
			case "cross session":
				prior.Session = "wrong"
			case "incomplete", "pending":
				saveHistory(t, s, parentHistoryRecord("earlier", "high"))
				prior.Complete = false
				if name == "pending" {
					prior.HTTPStatus = 0
				}
			case "reported model":
				prior.Model = "other-model"
			case "other endpoint":
				prior.HistoryProviderID = g.Config.High.historyIdentity()
				g.Config.High.BaseURL = "https://another-provider.invalid"
			case "mixed models":
				saveHistory(t, s, parentHistoryRecord("conflicting", "low"))
			case "pending conflict":
				pending := parentHistoryRecord("pending", "low")
				pending.Complete, pending.HTTPStatus = false, 0
				saveHistory(t, s, pending)
			case "worker":
				r = coopRequest(ExecutorModel, "x", "worker")
				r.Body = io.NopCloser(strings.NewReader(strings.Replace(complexThinkingRequest, "router-auto", ExecutorModel, 1)))
			case "auxiliary":
				r.Header.Set("x-claude-code-request-class", "auxiliary")
			case "no session":
				r.Header.Del("x-claude-code-session-id")
				r = withoutCooperationAlias(t, r)
			case "server state":
				r = request(`{"model":"router-coordinator","messages":[{"role":"user","content":"x"},{"role":"assistant","content":[{"type":"thinking","signature":"x"},{"type":"server_tool_use","id":"id"}]},{"role":"user","content":"继续"}]}`)
			case "isolated only":
				prior.Cooperation = &CooperationTrace{Role: "coordinator", TextAnswer: "fact"}
			case "worker compaction":
				r = withoutCooperationAlias(t, r)
				r.Header.Set("x-claude-code-request-class", "compaction")
				r.Header.Set("x-claude-code-agent-id", "unrelated")
			}
			if name != "no history" {
				saveHistory(t, s, prior)
			}
			coopSend(t, g, r, 409)
			if got := stepRecord(t, s); calls.Load() != 0 || got.RestoredTier != "" || got.Actual != "" || got.Error != "unknown_history_origin" {
				t.Fatal(name, got)
			}
		})
	}
}

func withoutCooperationAlias(t *testing.T, r *http.Request) *http.Request {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	r.Body = io.NopCloser(strings.NewReader(strings.Replace(string(raw), CoordinatorModel, "router-auto", 1)))
	return r
}

func TestRestoreMainOriginBeforeFlashFollowup(t *testing.T) {
	g, s, calls := followupFixture(t, `{"status":"answer","answer":"P1 和 P2"}`)
	original := stepRecord(t, s)
	for _, prompt := range []string{"new-question", "after-flash"} {
		g.Engine = NewEngine()
		g.RunID = newID()
		main := sendHandbackTurn(t, g, s, prompt, textFollowupBody(factsQuestion, false))
		rows, err := s.TaskRecords("session", prompt, 10)
		if err != nil || len(rows) != 2 {
			t.Fatal(err, rows)
		}
		if main.OriginRequestID != original.ID || main.RestoredTier != "high" || main.Actual != "low" || main.Cooperation.TextAnswer != "fact" {
			t.Fatal("isolated answer replaced history owner", main)
		}
	}
	if strings.Join(*calls, ",") != "parent,classifier,answer,classifier,answer" {
		t.Fatal(*calls)
	}
}

func TestRestoreMainOriginAfterIndependentReview(t *testing.T) {
	f := newReviewFixture(t)
	g := f.g
	coopSend(t, g, coopRequest(CoordinatorModel, "列出字段", ""), 200)
	coopSend(t, g, lockedQuestion("perf", perfQuestion, true), 200)
	coopHook(t, g, "session", "perf", "review", "reviewer", "SubagentStart", "")
	review := coopRequest(ReviewerModel, "独立复核", "review")
	review.Header.Set("x-claude-code-prompt-id", "perf")
	coopSend(t, g, review, 200)
	coopHook(t, g, "session", "perf", "review", "reviewer", "SubagentStop", `{"status":"changes_required"}`)
	g.Engine, g.RunID = NewEngine(), newID()
	coopSend(t, g, lockedQuestion("perf", perfQuestion, true), 200)
	got := stepRecord(t, f.s)
	if got.RestoredTier != "low" || got.Actual != "low" || f.classifies != 1 {
		t.Fatal("review changed the signed parent after restart", got.Decision, f.classifies)
	}
	saveHistory(t, f.s, parentHistoryRecord("different-parent", "high"))
	g.Engine, g.RunID = NewEngine(), newID()
	coopSend(t, g, lockedQuestion("perf", perfQuestion, true), 409)
	if got := stepRecord(t, f.s); got.Error != "unknown_history_origin" || got.Actual != "" || f.classifies != 1 {
		t.Fatal("review bypassed ambiguous history", got.Decision, f.classifies)
	}
}

func TestRestoreMainOriginAfterFlashFallback(t *testing.T) {
	g, s, _ := followupFixture(t, `{"status":"need_context"}`)
	r := request(textFollowupBody(factsQuestion, true))
	r.Header.Set("x-claude-code-prompt-id", "next")
	coopSend(t, g, r, 200)
	parent := stepRecord(t, s)
	if parent.Cooperation.TextAnswer != "parent_fallback" || parent.HistoryProviderID == "" {
		t.Fatal("missing parent evidence", parent)
	}
	g.Engine, g.RunID = NewEngine(), newID()
	g.Config.Classifier.Enabled = false
	coopSend(t, g, lockedQuestion("resumed", "继续", false), 200)
	if rec := stepRecord(t, s); rec.OriginRequestID != parent.ID || rec.RestoredTier != "high" || rec.Actual != "high" {
		t.Fatal("lost the actual parent on fallback", rec)
	}
}

func TestRestoreMainOriginDoesNotTrustServerState(t *testing.T) {
	for _, kind := range []string{"container", "after-local-rejection", "after-upstream-rejection"} {
		t.Run(kind, func(t *testing.T) {
			g, s, calls := lookupFixture(t)
			g.Config.Classifier.Enabled = false
			saveHistory(t, s, parentHistoryRecord("owner", "high"))
			if kind == "after-local-rejection" {
				limit := g.Config.High.ContextTokens
				g.Config.High.ContextTokens = 101
				coopSend(t, g, lockedQuestion("too-large", "继续", false), 400)
				g.Config.High.ContextTokens = limit
			}
			if kind == "after-upstream-rejection" {
				original := g.Client.Transport
				g.Client.Transport = lookupTransport(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					w.WriteHeader(503)
					return w.Result(), nil
				})
				coopSend(t, g, lockedQuestion("upstream-error", "继续", false), 503)
				g.Client.Transport = original
			}
			body := `{"model":"router-auto","messages":[{"role":"user","content":"start"},{"role":"assistant","content":[{"type":"thinking","signature":"old"},{"type":"server_tool_use","id":"id"}]},{"role":"user","content":"继续"}]}`
			if kind == "container" {
				body = strings.Replace(body, `,{"type":"server_tool_use","id":"id"}`, "", 1)
				body = strings.Replace(body, `"messages":`, `"container":"container-id","messages":`, 1)
			}
			coopSend(t, g, request(body), 409)
			if rec := stepRecord(t, s); rec.Error != "unknown_history_origin" || calls.Load() != 0 {
				t.Fatal(rec.Decision, calls.Load())
			}
		})
	}
}

func TestRestoreMainOriginCompactionAndTextLock(t *testing.T) {
	for _, class := range []string{"main", "compaction"} {
		t.Run(class, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Policy.AllowTextSwitch = false
			saveHistory(t, s, parentHistoryRecord("old", "low"))
			r := request(`{"model":"router-auto","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"prior"},{"role":"user","content":"continue"}]}`)
			r.Header.Set("x-claude-code-request-class", class)
			coopSend(t, g, r, 200)
			rec := stepRecord(t, s)
			if rec.Actual != "low" || rec.RestoredTier != "low" || rec.Decision.SwitchBlockedReason != "text_history_switch_disabled" {
				t.Fatal(rec)
			}
		})
	}
}

func TestRestoreMainOriginCleanAndFixedModes(t *testing.T) {
	for _, mode := range []string{"auto", "high", "low", "shadow"} {
		g, s, _ := lookupFixture(t)
		saveHistory(t, s, parentHistoryRecord("old", "high"))
		g.Config.Mode = mode
		r := coopRequest("router-auto", "列出字段", "")
		if mode != "auto" {
			r = withoutCooperationAlias(t, lockedQuestion("next", "继续", false))
		}
		coopSend(t, g, r, 200)
		rec := stepRecord(t, s)
		want := "low"
		if mode == "high" || mode == "shadow" {
			want = "high"
		}
		if rec.Actual != want || rec.RestoredTier != "" {
			t.Fatal(mode, rec)
		}
	}
}

func TestRestoreMainOriginRetainsLimitsAndPrivacy(t *testing.T) {
	g, s, calls := lookupFixture(t)
	g.Config.High.APIKey = "top-secret"
	g.Config.High.BaseURL = "https://fixture.invalid/private-path"
	prior := parentHistoryRecord("old", "high")
	prior.HistoryProviderID = g.Config.High.historyIdentity()
	saveHistory(t, s, prior)
	g.Config.High.APIKey = "rotated-key"
	g.Config.High.ContextTokens = 101
	g.Config.Classifier.Enabled = false
	coopSend(t, g, lockedQuestion("new", "继续", false), 400)
	rec := stepRecord(t, s)
	if rec.RestoredTier != "high" || rec.Error != "selected_model_context_limit" || calls.Load() != 0 {
		t.Fatal(rec)
	}
	raw, _ := json.Marshal(rec)
	for _, secret := range []string{"top-secret", "rotated-key", "private-path", "flash-signature"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("unexpected sensitive content in ledger")
		}
	}
}
