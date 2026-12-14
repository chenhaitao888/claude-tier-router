package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const factsQuestion = "那剩下两期是什么"

func TestFactualAndRecapBoundaries(t *testing.T) {
	simple := &QuestionReview{Tier: "low", Reason: "classifier_simple", Confidence: 0.9, HighParent: true}
	uncertain := &QuestionReview{Reason: "classifier_uncertain", Confidence: 0.55, HighParent: true}
	for _, tc := range []struct {
		text string
		q    *QuestionReview
		want string
	}{
		{factsQuestion, simple, "fact"}, {"P0 的 46 项是什么意思？", simple, "fact"},
		{"不要直接改文档，你直接总结给我", simple, "recap"}, {"汇总一起给我", uncertain, "recap"},
		{"总结一下执行结果", uncertain, "recap"},
		{"整理成表格", simple, "recap"}, {"没有重试", simple, ""}, {"traceId 全链路一致", simple, ""},
		{"汇总一下并评估整体风险", simple, ""}, {"汇总一下，改成三期一起上线", simple, ""},
		{"这三期必须一起上线", simple, ""}, {"剩下两期是什么，帮我修改方案", simple, ""},
		{factsQuestion, uncertain, ""}, {"汇总一起给我", &QuestionReview{Reason: "classifier_unavailable", HighParent: true}, ""},
		{"汇总一起给我", &QuestionReview{Tier: "high", Reason: "classifier_complex", HighParent: true}, ""},
		{"那剩下两期是什么", &QuestionReview{Tier: "low", Reason: "classifier_simple", Confidence: 0.84, HighParent: true}, ""},
		{"剩下两期是一起做的", simple, ""}, {"那剩下两期是什么？还要加上新的限制", simple, ""},
		{"那剩下两期是什么，必须一起做", simple, ""}, {"最新的金额是多少", simple, ""},
		{"What should we do next?", simple, ""}, {"What is the API key?", simple, ""},
		{"先读一下代码，剩下两期是什么？", simple, ""},
	} {
		if got := followupKind(tc.text, tc.q); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.text, got, tc.want)
		}
	}
	for _, text := range []string{"总结一下并判断能否上线", "汇总并评估风险", "请先重新核实再整理", "summarize and assess the risks"} {
		if tier, _, _ := Rule(Request{RequestClass: "main", Text: text}); tier != "high" {
			t.Error(text, tier)
		}
	}
}

func TestSummaryJudgmentPreservesProtectedParent(t *testing.T) {
	req := Request{Text: "汇总并判断是否上线", HasHistory: true, Protected: true,
		ProtectionReasons: []string{"thinking"}, RequestClass: "main", CooperationRole: "coordinator"}
	tier, reason, confidence := Rule(req)
	d := Decide(testConfig(), req, &branch{Current: "low"}, tier, reason, confidence)
	if d.Recommended != "high" || d.Selected != "low" || d.SwitchAllowed {
		t.Fatal("a summary signal alone bypassed history protection", d)
	}
}

func textFollowupBody(question string, stream bool) string {
	return fmt.Sprintf(`{"model":"router-coordinator","stream":%t,"max_tokens":500,"tools":[{"name":"Agent"},{"name":"Bash"}],"system":"respect workspace constraints","messages":[
		{"role":"user","content":"original question"},
		{"role":"assistant","content":[{"type":"tool_use","id":"call","name":"Bash","input":{"command":"private-command"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"call","content":"private-tool-result"}]},
		{"role":"assistant","content":[{"type":"thinking","signature":"private-signature","thinking":"private-thought"},{"type":"text","text":"P0 有 46 项，P1 有 60 项，P2 有 3 项。"}]},
		{"role":"user","content":[{"type":"text","text":"<system-reminder>private-reminder</system-reminder>"},{"type":"text","text":%q}]}]}`, stream, question)
}

func followupFixture(t *testing.T, answer string) (*Gateway, *Store, *[]string) {
	t.Helper()
	g, s, _ := lookupFixture(t)
	g.Config.Cooperation.FlashFollowups = true
	var calls []string
	tr := lookupTransport(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Model    string
			System   any
			Tools    []any
			Stream   bool
			Messages []struct{ Content json.RawMessage }
		}
		if err = json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		out := httptest.NewRecorder()
		text := "parent reply"
		switch {
		case body.Model == g.Config.High.Model:
			calls = append(calls, "parent")
			if r.Header.Get("x-claude-code-prompt-id") == "next" && !bytes.Contains(raw, []byte("private-signature")) {
				t.Fatal("fallback lost protected history")
			}
		case len(body.Messages) == 1 && bytes.Contains(body.Messages[0].Content, []byte("recent_context")):
			calls = append(calls, "classifier")
			text = `{"tier":"low","reason":"simple","confidence":0.9}`
			if bytes.Contains(raw, []byte("private-")) || bytes.Contains(raw, []byte("60 项")) {
				t.Fatal("classification leaked context")
			}
		default:
			calls = append(calls, "answer")
			if body.Model != g.Config.Low.Model || len(body.Tools) != 0 || body.Stream || len(body.Messages) != 1 ||
				bytes.Contains(raw, []byte("private-")) || !bytes.Contains(raw, []byte("60 项")) || !bytes.Contains(raw, []byte("workspace constraints")) {
				t.Fatal("wrong isolated request")
			}
			if answer == "http-error" {
				out.WriteHeader(502)
				return out.Result(), nil
			}
			text = answer
		}
		message := map[string]any{"id": "msg_fixture", "model": body.Model, "role": "assistant", "type": "message", "content": []any{map[string]string{"type": "text", "text": text}}, "stop_reason": "end_turn", "usage": map[string]int{"input_tokens": 20, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0, "output_tokens": 12}}
		if text == "tool" {
			message["content"] = []any{map[string]string{"type": "tool_use", "name": "Bash"}}
		}
		if text == "truncated" {
			message["stop_reason"] = "max_tokens"
		}
		jsonResponse(out, message)
		return out.Result(), nil
	})
	g.Client.Transport = tr
	g.streamClient.Transport = tr
	coopSend(t, g, coopRequest(CoordinatorModel, "设计并发架构", ""), 200)
	return g, s, &calls
}

func TestFlashFollowupDeliveryAndParentIsolation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, q := range []string{factsQuestion, "不要直接改文档，你直接总结给我"} {
			g, s, calls := followupFixture(t, `{"status":"answer","answer":"P1 有 60 项，P2 有 3 项。"}`)
			r := request(textFollowupBody(q, stream))
			r.Header.Set("x-claude-code-prompt-id", "next")
			w := coopSend(t, g, r, 200)
			if strings.Join(*calls, ",") != "parent,classifier,answer" {
				t.Fatal(*calls)
			}
			if !strings.Contains(w.Body.String(), "P1 有 60 项") || strings.Contains(w.Body.String(), "status") {
				t.Fatal(w.Body.String())
			}
			if stream {
				var obs observer
				obs.Feed(w.Body.Bytes())
				if !obs.Complete() || obs.Model != g.Config.Low.Model || obs.StopReason != "end_turn" || num(obs.Usage.Output) != 12 {
					t.Fatal(obs)
				}
			} else {
				var msg standaloneReply
				if json.Unmarshal(w.Body.Bytes(), &msg) != nil || msg.Model != g.Config.Low.Model || msg.Role != "assistant" {
					t.Fatal(w.Body.String())
				}
			}
			tasks, err := s.Tasks(g.Config, 10)
			if err != nil || tasks.Total != 2 {
				t.Fatal(tasks, err)
			}
			task := tasks.Tasks[0]
			if task.Low != 1 || task.High != 0 || task.ClassifierRequests != 1 || task.TextAnswer == "" || len(task.CooperationRuns) != 0 || task.CooperationStages["direct"].Usage.Low.Requests != 1 {
				t.Fatal(task)
			}
			b, release := g.Engine.Acquire("session\x00\x00main")
			if b.Current != "high" {
				t.Fatal("Flash answer overwrote parent origin", b.Current)
			}
			release()
			// A repeated prompt cannot start another isolated attempt.
			again := request(textFollowupBody(q, false))
			again.Header.Set("x-claude-code-prompt-id", "next")
			coopSend(t, g, again, 200)
			if strings.Join(*calls, ",") != "parent,classifier,answer,parent" {
				t.Fatal(*calls)
			}
		}
	}
}

func TestFlashFollowupFallbackAccounting(t *testing.T) {
	for _, answer := range []string{`{"status":"need_context"}`, `{"status":"need_context","status":"answer","answer":"bad"}`, "invalid", "tool", "truncated", "http-error", `{"status":"answer","answer":""}`} {
		t.Run(answer, func(t *testing.T) {
			g, s, calls := followupFixture(t, answer)
			r := request(textFollowupBody(factsQuestion, true))
			r.Header.Set("x-claude-code-prompt-id", "next")
			w := coopSend(t, g, r, 200)
			if strings.Join(*calls, ",") != "parent,classifier,answer,parent" || !strings.Contains(w.Body.String(), "parent reply") || strings.Contains(w.Body.String(), "need_context") {
				t.Fatal(*calls, w.Body.String())
			}
			var tasks TaskPage
			getPage(t, g, "/api/tasks", &tasks)
			task := tasks.Tasks[0]
			if task.Low != 1 || task.High != 1 || task.ClassifierRequests != 1 || task.TextAnswer != "parent_fallback" {
				t.Fatal(task)
			}
			records, err := s.TaskRecords("session", "next", 10)
			if err != nil || len(records) != 3 {
				t.Fatal(records, err)
			}
			if records[2].ID != w.Header().Get("X-Router-Request-Id") || records[2].ParentID != records[0].ID || records[2].Actual != "high" {
				t.Fatal("fallback identity lost")
			}
		})
	}
}

func TestFlashFollowupHistoryBounds(t *testing.T) {
	body := textFollowupBody("汇总一起给我", false)
	body = strings.Replace(body, "original question", strings.Repeat("A", 13000), 1)
	req, err := ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(visibleConversation(req, true)) != 0 {
		t.Fatal("partial recap should stay with its parent")
	}
	if len(visibleConversation(req, false)) != 2 {
		t.Fatal("fact lookup should retain the last complete answer")
	}
}

func TestRecapRetainsCorrectionsAndRejectsPartialHistory(t *testing.T) {
	body := textFollowupBody("汇总一起给我", false)
	mixed := strings.Replace(body, `"content":"private-tool-result"}`, `"content":"private-tool-result"},{"type":"text","text":"更正为 48 项"}`, 1)
	req, err := ParseRequest([]byte(mixed))
	if err != nil {
		t.Fatal(err)
	}
	turns := visibleConversation(req, true)
	raw, _ := json.Marshal(turns)
	if len(turns) != 0 && (!bytes.Contains(raw, []byte("更正为 48 项")) || bytes.Contains(raw, []byte("private-tool-result"))) {
		t.Fatal("recap dropped a user correction or included tool output", string(raw))
	}
	partial := strings.Replace(body, "original question", "This session is being continued from a previous conversation.", 1)
	req, err = ParseRequest([]byte(partial))
	if err != nil || len(visibleConversation(req, true)) != 0 {
		t.Fatal("recap crossed a history boundary", err)
	}
}

func TestFlashFollowupPricesTheFullParentAndAccountsForTruncation(t *testing.T) {
	g, s, calls := followupFixture(t, "truncated")
	// At equal input rates only the shorter, isolated request saves money.
	prices := &Prices{Currency: "USD", Input: 1, Output: 1, Version: "test"}
	g.Config.High.Prices, g.Config.Low.Prices = prices, prices
	body := strings.Replace(textFollowupBody(factsQuestion, false), "private-tool-result", strings.Repeat("private-tool-result", 500), 1)
	r := request(body)
	r.Header.Set("x-claude-code-prompt-id", "next")
	coopSend(t, g, r, 200)
	if strings.Join(*calls, ",") != "parent,classifier,answer,parent" {
		t.Fatal("wrong cost baseline or missing fallback", *calls)
	}
	records, err := s.TaskRecords("session", "next", 10)
	if err != nil || len(records) != 3 {
		t.Fatal(records, err)
	}
	attempt, parent := records[0], records[2]
	if attempt.CostAmount == nil || parent.CostAmount == nil || attempt.StopReason != "max_tokens" ||
		attempt.Error == "" || attempt.Decision.ComparisonHigh == nil || parent.Decision.ComparisonHigh == nil ||
		*attempt.Decision.ComparisonHigh != *parent.Decision.ComparisonHigh || *attempt.Decision.ComparisonLow >= *attempt.Decision.ComparisonHigh {
		t.Fatal("incorrect alternative cost or unrecorded usage", attempt, parent)
	}
}

func TestFlashFollowupKeepsCheaperCachedParent(t *testing.T) {
	g, _, calls := followupFixture(t, "unexpected")
	g.Config.High.Prices, g.Config.Low.Prices = testConfig().High.Prices, testConfig().Low.Prices
	raw := textFollowupBody(factsQuestion, false)
	req, err := ParseRequest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.RequestClass, req.CooperationRole = "main", "coordinator"
	q := &QuestionReview{Tier: "low", Reason: "classifier_simple", Confidence: 0.9, HighParent: true}
	cached := 0.000001
	rec := Record{Decision: Decision{HighNativeCost: &cached, HighCurrency: "USD"}, Cooperation: &CooperationTrace{}}
	if g.tryTextFollowup(httptest.NewRecorder(), request(raw), req, &rec, q) || len(*calls) != 1 {
		t.Fatal("ignored the cached price of the full request", *calls)
	}
}

func TestFlashFollowupGuards(t *testing.T) {
	for _, name := range []string{"opt-out", "switch blocked", "image", "server state", "new decision", "tool required", "format", "legacy format", "capacity", "missing evidence", "correction"} {
		t.Run(name, func(t *testing.T) {
			g, _, calls := followupFixture(t, "unexpected")
			body := textFollowupBody(factsQuestion, false)
			switch name {
			case "opt-out":
				g.Config.Cooperation.FlashFollowups = false
			case "switch blocked":
				g.Config.Policy.AllowTextSwitch = false
			case "image":
				body = strings.Replace(body, `"content":"original question"`, `"content":[{"type":"image"}]`, 1)
			case "server state":
				body = strings.Replace(body, `"type":"thinking"`, `"type":"server_tool_use"`, 1)
			case "new decision":
				body = strings.Replace(body, factsQuestion, "汇总一下并判断是否有风险", 1)
			case "tool required":
				body = strings.Replace(body, `"stream":false`, `"stream":false,"tool_choice":{"type":"any"}`, 1)
			case "format":
				body = strings.Replace(body, `"stream":false`, `"stream":false,"output_config":{"format":{"type":"json_schema"}}`, 1)
			case "legacy format":
				body = strings.Replace(body, `"stream":false`, `"stream":false,"output_format":{"type":"json_schema"}`, 1)
			case "capacity":
				g.Config.Low.ContextTokens = 200
			case "missing evidence":
				body = strings.Replace(body, "P0 有 46 项，P1 有 60 项，P2 有 3 项。", "", 1)
			case "correction":
				body = strings.Replace(body, factsQuestion, "没有重试", 1)
			}
			r := request(body)
			r.Header.Set("x-claude-code-prompt-id", "next")
			coopSend(t, g, r, 200)
			if strings.Contains(strings.Join(*calls, ","), "answer") || (*calls)[len(*calls)-1] != "parent" {
				t.Fatal(*calls)
			}
		})
	}
}
