package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const jevReply = `{"model":"typesafe/jev-1.14-20261014","answers":{"next_step":{"type":"choice","choice":"high","probabilities":{"low":0.03,"high":0.95,"uncertain":0.02},"confidence":0.925}},"usage":{"cost":0.00001}}`

func comparisonAPI(t *testing.T, g *Gateway, method, path, body string, want int) []byte {
	t.Helper()
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body)))
	if w.Code != want {
		t.Fatalf("%s got %d: %s", path, w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

func TestJevObservesSameStepWithoutBlockingOrRouting(t *testing.T) {
	flashInput := make(chan string, 1)
	old, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			System   string
			Messages []struct{ Content string }
		}
		json.NewDecoder(r.Body).Decode(&payload)
		if strings.HasPrefix(payload.System, "Classify") {
			flashInput <- payload.Messages[0].Content
			io.WriteString(w, `{"type":"message","stop_reason":"end_turn","content":[{"type":"text","text":"{\"tier\":\"low\",\"confidence\":0.9,\"reason\":\"simple\"}"}],"usage":{"input_tokens":10,"output_tokens":10}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.ReplaceAll(goodStream, "test-opus", "test-flash"))
	})
	release := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/api/alpha/decisions" || r.Header.Get("Authorization") != "Bearer fixture-jev" || r.Header.Get("x-api-key") != "" || r.Header.Get("x-claude-code-session-id") != "" || r.Header.Get("anthropic-beta") != "" {
			t.Error("wrong Decisions endpoint or credentials")
		}
		var p struct {
			Model     string
			State     json.RawMessage
			Questions map[string]struct {
				Type     string
				Criteria map[string]string
			}
		}
		if json.NewDecoder(r.Body).Decode(&p) != nil || p.Model != "typesafe/jev-1.14" || p.Questions["next_step"].Type != "choice" || len(p.Questions["next_step"].Criteria) != 3 {
			t.Error("invalid Jev payload")
		}
		if string(p.State) != <-flashInput || strings.Contains(string(p.State), "excluded-sentinel") {
			t.Error("different state or leaked system context")
		}
		select {
		case <-release:
			io.WriteString(w, jevReply)
		case <-r.Context().Done():
		}
	}))
	defer remote.Close()
	c := old.Config
	c.Mode = "auto"
	c.Classifier.Enabled = true
	c.Jev = JevConfig{Enabled: true, Endpoint: remote.URL + "/api/alpha/decisions", APIKey: "fixture-jev"}
	g := NewGateway(c, s)
	defer g.Close()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		body := strings.Replace(sample, "explain this function", "<system-reminder>excluded-sentinel</system-reminder>查完剩余城市", 1)
		g.ServeHTTP(w, request(body))
		done <- w
	}()
	var id string
	select {
	case w := <-done:
		id = w.Header().Get("X-Router-Request-Id")
		if w.Code != 200 || id == "" || !strings.Contains(w.Body.String(), "test-flash") {
			t.Fatal(w.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("main request blocked by the observer")
	}
	close(release)
	g.jev.active.Wait()
	label := fmt.Sprintf(`{"request_id":%q,"expected":"high"}`, id)
	comparisonAPI(t, g, "POST", "/api/jev-label", label, 200)
	read := func() comparisonPage {
		var out comparisonPage
		raw := comparisonAPI(t, g, "GET", "/api/jev-comparisons?filter=disagreement", "", 200)
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "查完剩余城市") || strings.Contains(string(raw), "fixture-jev") {
			t.Fatal("raw input or credentials persisted")
		}
		return out
	}
	page := read()
	if page.Total != 1 || page.Samples[0].Actual != "low" || page.Samples[0].Baseline != "low" || page.Samples[0].Result.Choice != "high" || page.Samples[0].Result.Model != "typesafe/jev-1.14-20261014" {
		t.Fatal(page)
	}
	counts := page.Counts["flash"]
	if counts.ExpectedHigh != 1 || counts.Baseline.FalseLow != 1 || counts.Jev.FalseLow != 0 || counts.KnownCostUSD != 0.00001 {
		t.Fatal(counts)
	}
	comparisonAPI(t, g, "POST", "/api/jev-label", strings.Replace(label, "high", "low", 1), 200)
	counts = read().Counts["flash"]
	if counts.Labeled != 1 || counts.ExpectedHigh != 0 || counts.Jev.FalseHigh != 1 {
		t.Fatal(counts)
	}
	sum, err := s.Summary()
	if err != nil || sum.Low != 1 || sum.High != 0 || sum.ClassifierRequests != 1 {
		t.Fatal(sum, err)
	}
	comparisonAPI(t, g, "POST", "/api/jev-label", strings.Replace(label, "high", "", 1), 200)
	if read().Counts["flash"].Labeled != 0 {
		t.Fatal("label not cleared")
	}
	comparisonAPI(t, g, "POST", "/api/jev-label", `{"request_id":"bogus","expected":"high"}`, 404)
	comparisonAPI(t, g, "POST", "/api/jev-label", `{"request_id":"bogus","expected":"foo"}`, 400)
}

func TestJevSamplesBackgroundRulesAndKeepsFailuresSeparate(t *testing.T) {
	old, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, goodStream)
	})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(429) }))
	defer remote.Close()
	percent := 100
	c := old.Config
	c.Mode = "auto"
	c.Jev = JevConfig{Enabled: true, APIKey: "fixture", Endpoint: remote.URL + "/decisions", RuleSamplePercent: &percent}
	g := NewGateway(c, s)
	defer g.Close()
	r := request(strings.Replace(sample, "explain this function", "analyze architecture", 1))
	r.Header.Set("x-claude-code-request-class", "auxiliary")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	g.jev.active.Wait()
	page, err := s.comparisonPage(context.Background(), Pagination{Page: 1, PageSize: 10}, g.RunID, "")
	if err != nil || w.Code != 200 || page.Total != 1 {
		t.Fatal(page, err)
	}
	v := page.Samples[0]
	if v.Source != "rule" || v.Baseline != "high" || v.Result.Reason != "complexity_rule" || v.Result.HTTPStatus != 429 || v.Result.Status != "http_error" || page.Counts["rule"].Valid != 0 || v.Actual != "high" || v.Class != "auxiliary" {
		t.Fatalf("%+v", v)
	}
	percent = 0
	g.ServeHTTP(httptest.NewRecorder(), request(sample))
	g.jev.active.Wait()
	page, _ = s.comparisonPage(context.Background(), Pagination{Page: 1, PageSize: 10}, "", "")
	if page.Total != 1 {
		t.Fatal(page)
	}
	other := NewGateway(old.Config, s)
	raw := comparisonAPI(t, other, "GET", "/api/jev-comparisons?scope=current", "", 200)
	if !strings.Contains(string(raw), `"total":0`) {
		t.Fatal(string(raw))
	}
	raw = comparisonAPI(t, other, "GET", "/api/jev-comparisons?scope=all", "", 200)
	if !strings.Contains(string(raw), `"total":1`) {
		t.Fatal(string(raw))
	}
}

func TestJevRejectsMalformedAnswers(t *testing.T) {
	for _, body := range []string{strings.Replace(jevReply, `"type":"choice"`, `"type":"score"`, 1), strings.Replace(jevReply, `"low":0.03`, `"extra":0.03`, 1), strings.Replace(jevReply, "0.95", "0.5", 1), strings.Replace(jevReply, `"choice":"high"`, `"choice":"low"`, 1)} {
		remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }))
		g := NewGateway(Config{}, nil)
		var result JevResult
		g.askJev(context.Background(), JevConfig{Endpoint: remote.URL, APIKey: "fixture"}, `{}`, &result)
		remote.Close()
		if result.Status != "invalid_response" || result.Choice != "" {
			t.Fatal(result)
		}
	}
}

func TestFirstPassOutcomeCountsOnceAndSurvivesLegacyEdits(t *testing.T) {
	g, s := fixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, goodStream)
	})
	g.ServeHTTP(httptest.NewRecorder(), request(sample))
	for _, tc := range []struct {
		mark          string
		rated, passed int
	}{
		{"", 0, 0}, {"rework", 1, 0}, {"", 1, 0}, {"passed", 1, 1}, {"unknown", 0, 0},
	} {
		if err := s.Feedback(Feedback{Session: "session", Prompt: "task", Outcome: "passed", FirstAttempt: tc.mark}); err != nil {
			t.Fatal(err)
		}
		sum, err := s.Summary()
		if err != nil || sum.FirstAttemptRated != tc.rated || sum.FirstAttemptPassed != tc.passed || sum.Passed != 1 {
			t.Fatal(sum, err)
		}
	}
}

func TestJevBoundedTimeoutAndIndependentAbstentions(t *testing.T) {
	old, s := fixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, goodStream)
	})
	entered := make(chan struct{}, 4)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		entered <- struct{}{}
		<-r.Context().Done()
	}))
	defer remote.Close()
	n := 100
	c := old.Config
	c.Mode = "auto"
	c.Jev = JevConfig{Enabled: true, APIKey: "fixture", Endpoint: remote.URL + "/decisions", RuleSamplePercent: &n, TimeoutMS: 1200}
	g := NewGateway(c, s)
	defer g.Close()
	for range 4 {
		g.ServeHTTP(httptest.NewRecorder(), request(sample))
		select {
		case <-entered:
		case <-time.After(time.Second * 2):
			t.Fatal("no Jev request")
		}
	}
	g.ServeHTTP(httptest.NewRecorder(), request(sample))
	g.jev.active.Wait()
	page, err := s.comparisonPage(context.Background(), Pagination{Page: 1, PageSize: 10}, g.RunID, "")
	if err != nil || page.Total != 4 || g.jev.busy.Load() != 1 || page.Counts["rule"].Valid != 0 {
		t.Fatal(page, err)
	}
	for _, v := range page.Samples {
		if v.Result.Status != "timeout" || v.Actual != "low" {
			t.Fatal(v)
		}
	}
	for i, v := range page.Samples {
		r := JevResult{Status: "ok", Choice: "uncertain"}
		baseline := "high"
		if i%2 == 0 {
			r.Choice = "low"
			baseline = "uncertain"
		}
		if !g.saveJev(v.RequestID, "rule", baseline, r) {
			t.Fatal("save")
		}
		// Baseline belongs to the initial observation, subsequent writes only finalize Jev.
		comparisonAPI(t, g, "POST", "/api/jev-label", fmt.Sprintf(`{"request_id":%q,"expected":"high"}`, v.RequestID), 200)
	}
	page, err = s.comparisonPage(context.Background(), Pagination{Page: 1, PageSize: 10}, g.RunID, "")
	counts := page.Counts["rule"]
	if err != nil || counts.ExpectedHigh != 4 || counts.Baseline.FalseLow != 4 || counts.Jev.Abstained != 2 || counts.Jev.FalseLow != 2 {
		t.Fatal(counts, err)
	}
}

func TestJevCredentialsAndEndpointConfiguration(t *testing.T) {
	c := testConfig()
	c.High.APIKey, c.Low.APIKey = "fixture-high", "fixture-low"
	t.Setenv("OPENROUTER_API_KEY", "")
	if err := c.CheckSecrets(); err != nil {
		t.Fatal("old config requires Jev key", err)
	}
	c.Jev.Enabled = true
	if c.CheckSecrets() == nil {
		t.Fatal("expected missing Jev credential")
	}
	t.Setenv("OPENROUTER_API_KEY", "env-fixture")
	if c.CheckSecrets() != nil || c.Jev.Key() != "env-fixture" {
		t.Fatal("Jev env key not resolved")
	}
	c.Jev.APIKey = "inline-fixture"
	if c.Jev.Key() != "inline-fixture" {
		t.Fatal("inline key did not take precedence")
	}
	for _, endpoint := range []string{"http://company.example/api/alpha/decisions", "https://user:pass@company.example/decisions", "https://company.example/decisions?key=secret"} {
		c.Jev.Endpoint = endpoint
		if c.Validate() == nil {
			t.Fatal("accepted invalid endpoint")
		}
	}
	c.Jev.Endpoint = "https://company.example/openrouter/api/alpha/decisions"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}
