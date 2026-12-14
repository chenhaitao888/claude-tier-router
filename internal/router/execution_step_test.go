package router

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const appendPricingRequest = "创建时会把计价字段写入明细表，追加时也补上。只补新架构的追加就行了"

func TestArchitectureScopeAndRisk(t *testing.T) {
	for _, tc := range []struct{ task, reason string }{
		{appendPricingRequest, "uncertain"},
		{"只在新架构下补齐这两个字段", "uncertain"},
		{"修改现有架构里的计价参数映射", "uncertain"},
		{"列出新架构下的字段名", "lookup_task_rule"},
		{"帮我设计新架构的追加流程", "complexity_rule"},
		{"在新架构的追加中补上字段，同时分析并发风险", "complexity_rule"},
		{"先补齐新架构里的字段，再评估旧架构的迁移方案", "complexity_rule"},
		{"修改新架构下的追加，检查架构边界", "complexity_rule"},
		{"新架构的接口补上鉴权", "complexity_rule"},
		{"修改新架构下的死锁处理", "complexity_rule"},
		{"修改新架构下的缓存，修复数据竞态", "complexity_rule"},
		{"在现有架构中添加身份认证", "complexity_rule"},
		{"同步到新架构的接口并检查数据一致性", "complexity_rule"},
		{"列出新架构下的字段并修改事务隔离级别", "complexity_rule"},
		{"列出新架构下的表名，并添加请求签名校验", "complexity_rule"},
		{"修改现有架构里的映射并运行定向测试", "uncertain"},
		{"修改现有的分布式架构", "complexity_rule"},
	} {
		_, reason, _ := Rule(Request{RequestClass: "main", Text: tc.task})
		if reason != tc.reason {
			t.Errorf("%s got %s want %s", tc.task, reason, tc.reason)
		}
	}
	for _, class := range []string{"auxiliary", "compaction"} {
		if tier, _, _ := Rule(Request{RequestClass: class, Text: appendPricingRequest}); tier != "high" {
			t.Error(class, tier)
		}
	}
}

func TestScopedFirstQuestionUsesClassifier(t *testing.T) {
	f := newReviewFixture(t)
	coopSend(t, f.g, coopRequest(CoordinatorModel, appendPricingRequest, ""), 200)
	if f.classifies != 1 || len(f.models) != 1 || f.models[0] != f.g.Config.Low.Model {
		t.Fatal("a scoped change should reach the classifier", f.classifies, f.models)
	}
	coopSend(t, f.g, coopRequest(CoordinatorModel, "设计新架构的计价模块", ""), 200)
	if f.classifies != 1 || f.models[1] != f.g.Config.High.Model {
		t.Fatal("explicit architecture design should stay high", f.classifies, f.models)
	}
}

func writeCall(id, path string) batchEvent {
	input, _ := json.Marshal(map[string]any{"file_path": path, "old_string": "private-before", "new_string": "private-after", "replace_all": false})
	return batchEvent{Session: "session", Prompt: "task", Event: "PreToolUse", Tool: "Edit", Call: id, Input: input}
}

// A real hook denial is returned as a tool error. The client may also
// append a separate system message after the last tool result.
func stepPayload(t *testing.T, calls []batchEvent, failed, signed bool, extra string) string {
	t.Helper()
	var tools, results []any
	if signed {
		tools = append(tools, map[string]string{"type": "thinking", "thinking": "private", "signature": "sig"})
	}
	for _, e := range calls {
		tools = append(tools, map[string]any{"type": "tool_use", "id": e.Call, "name": e.Tool, "input": e.Input})
		results = append(results, map[string]any{"type": "tool_result", "tool_use_id": e.Call, "is_error": failed, "content": "fixture"})
	}
	if extra != "" {
		results = append(results, map[string]string{"type": "text", "text": extra})
	}
	raw, err := json.Marshal(map[string]any{"model": CoordinatorModel, "max_tokens": 100, "tools": []any{map[string]string{"name": "Agent"}},
		"messages": []any{
			map[string]any{"role": "user", "content": appendPricingRequest},
			map[string]any{"role": "assistant", "content": tools},
			map[string]any{"role": "user", "content": results},
			map[string]any{"role": "system", "content": []any{map[string]string{"type": "text", "text": "PreToolUse:Edit hook additional context: fixture"}}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func stepRecord(t *testing.T, s *Store) Record {
	t.Helper()
	rows, err := s.Records(1)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	return rows[0]
}

func TestScopedEditReplay(t *testing.T) {
	for _, signed := range []bool{false, true} {
		t.Run(fmt.Sprint("signed-", signed), func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Classifier.Enabled = false
			g.Config.Cooperation.ExecutionCheckpoint = "handoff"
			first := []batchEvent{writeCall("a", "First.java"), writeCall("b", "Second.java")}
			emitBatch(t, g, "task", CoordinatorModel, appendPricingRequest, true, true, first...)
			for _, e := range first {
				if executionEvent(t, g, e) != "deny" {
					t.Fatal("initial handoff missing")
				}
			}
			second := []batchEvent{writeCall("c", "Second.java"), writeCall("d", "First.java")}
			emitBatchRequest(t, g, request(stepPayload(t, first, true, signed, "")), false, second...)
			if rec := stepRecord(t, s); rec.Decision.Reasons[0] != stepHandoff || rec.Actual != "high" {
				t.Fatal(rec.Decision)
			}
			for _, e := range second {
				if executionEvent(t, g, e) != "deny" || executionEvent(t, g, e) != "deny" {
					t.Fatal("same edit escaped by reordering or changing IDs")
				}
			}
			third := []batchEvent{writeCall("e", "First.java"), writeCall("f", "Second.java")}
			emitBatchRequest(t, g, request(stepPayload(t, second, true, signed, "")), true, third...)
			if rec := stepRecord(t, s); rec.Decision.Reasons[0] != stepRetry {
				t.Fatal(rec.Decision)
			}
			for _, e := range third {
				if hint := executionEvent(t, g, e); hint != "" {
					t.Fatal("unbounded retry", hint)
				}
			}
			build := batchEvent{Session: "session", Prompt: "task", Event: "PreToolUse", Tool: "Bash", Call: "build", Input: json.RawMessage(`{"command":"mvn compile"}`)}
			emitBatchRequest(t, g, request(stepPayload(t, third, false, signed, "")), false, build)
			check := stepRecord(t, s)
			if check.Decision.Reasons[0] != stepCheck || check.Decision.Recommended != "low" || (check.Actual == "high") != signed {
				t.Fatal("wrong check recommendation or broken origin lock", check.Decision)
			}
			if executionEvent(t, g, build) == "deny" {
				t.Fatal("check blocked a shell command")
			}
			emitBatchRequest(t, g, request(stepPayload(t, []batchEvent{build}, false, signed, "")), false)
			if rec := stepRecord(t, s); rec.Decision.Reasons[0] != stepReview || rec.Actual != "high" {
				t.Fatal("verification must return to the parent", rec.Decision)
			}
			tasks, err := s.Tasks(g.Config, 10)
			if err != nil || tasks.Total != 1 || !strings.Contains(strings.Join(tasks.Tasks[0].ExecutionSignals, ","), "write_retry_handoff") {
				t.Fatal(err, tasks)
			}
			var signals string
			if err := s.db.QueryRow("SELECT group_concat(signal) FROM execution_calls").Scan(&signals); err != nil || strings.Contains(signals, "private-") || strings.Contains(signals, ".java") {
				t.Fatal("stored raw tool input", err)
			}
		})
	}
}

func TestStepRequiresConsistentPauseReceipts(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		g, s, _ := lookupFixture(t)
		g.Config.Classifier.Enabled = false
		g.Config.Cooperation.ExecutionCheckpoint = "handoff"
		calls := []batchEvent{writeCall("a", "A.go"), writeCall("b", "B.go")}
		emitBatch(t, g, "task", CoordinatorModel, appendPricingRequest, true, true, calls...)
		for _, e := range calls {
			if executionEvent(t, g, e) != "deny" {
				t.Fatal("expected first pause")
			}
		}
		body := stepPayload(t, calls, false, false, "")
		if mixed {
			body = strings.Replace(body, `"is_error":false`, `"is_error":true`, 1)
		}
		retry := writeCall("retry", "A.go")
		emitBatchRequest(t, g, request(body), false, retry)
		reason := stepRecord(t, s).Decision.Reasons[0]
		if reason == stepHandoff || (mixed && reason != "tool_error_signal") || executionEvent(t, g, retry) == "deny" {
			t.Fatalf("unexpected handoff for inconsistent receipts: mixed=%t reason=%s", mixed, reason)
		}
	}
}

func TestStepCheckAfterDirectFlashEdit(t *testing.T) {
	const task = "补上缺失的注释，运行定向测试"
	for _, signed := range []bool{false, true} {
		g, s, _ := lookupFixture(t)
		g.Config.Classifier.Enabled = false
		g.Config.Cooperation.ExecutionCheckpoint = "handoff"
		edit := writeCall("edit", "doc.go")
		emitBatch(t, g, "task", CoordinatorModel, task, true, false, edit)
		if stepRecord(t, s).Actual != "low" || executionEvent(t, g, edit) != "" {
			t.Fatal("direct Flash edit should proceed")
		}
		result := func(e batchEvent) string {
			return strings.Replace(stepPayload(t, []batchEvent{e}, false, signed, ""), appendPricingRequest, task, 1)
		}
		check := batchEvent{Session: "session", Prompt: "task", Event: "PreToolUse", Tool: "Bash", Call: "test"}
		emitBatchRequest(t, g, request(result(edit)), true, check)
		if rec := stepRecord(t, s); rec.Decision.Reasons[0] != stepCheck || rec.Actual != "low" {
			t.Fatal("lost Flash edit receipt", rec.Decision)
		}
		emitBatchRequest(t, g, request(result(check)), false)
		rec := stepRecord(t, s)
		if rec.Decision.Reasons[0] != stepReview || rec.Decision.Recommended != "high" || (rec.Actual == "low") != signed {
			t.Fatal("check review did not respect signed Flash history", rec.Decision)
		}
	}
}

func TestStepHookReplayPreservesOriginalDigest(t *testing.T) {
	g, _, _ := lookupFixture(t)
	g.Config.Classifier.Enabled = false
	g.Config.Cooperation.ExecutionCheckpoint = "handoff"
	first := writeCall("a", "A.go")
	emitBatch(t, g, "task", CoordinatorModel, appendPricingRequest, true, false, first)
	if executionEvent(t, g, first) != "deny" || executionEvent(t, g, writeCall("a", "B.go")) != "deny" {
		t.Fatal("redelivery changed the pause decision")
	}
	retry := writeCall("b", "A.go")
	emitBatchRequest(t, g, request(stepPayload(t, []batchEvent{first}, true, false, "")), false, retry)
	if executionEvent(t, g, retry) != "deny" {
		t.Fatal("a redelivered hook replaced the digest of the original edit")
	}
}

func TestStepRetryOnlyPausesUnchangedWrites(t *testing.T) {
	g, _, _ := lookupFixture(t)
	g.Config.Classifier.Enabled = false
	g.Config.Cooperation.ExecutionCheckpoint = "handoff"
	first := []batchEvent{writeCall("a", "A.go"), writeCall("b", "B.go")}
	emitBatch(t, g, "task", CoordinatorModel, appendPricingRequest, true, true, first...)
	for _, e := range first {
		if executionEvent(t, g, e) != "deny" {
			t.Fatal("missing initial handoff")
		}
	}
	changed := writeCall("c", "B.go")
	changed.Input = json.RawMessage(strings.Replace(string(changed.Input), "private-after", "different", 1))
	repeated := writeCall("d", "A.go")
	repeated.Input = json.RawMessage(`{"replace_all":false, "old_string":"private-before", "new_string":"private-after", "file_path":"A.go"}`)
	emitBatchRequest(t, g, request(stepPayload(t, first, true, false, "")), true, changed, repeated)
	if executionEvent(t, g, changed) != "" || executionEvent(t, g, repeated) != "deny" {
		t.Fatal("expected only the equivalent edit to pause after reordering")
	}
}

func TestScopedWriteRetryIsolation(t *testing.T) {
	for _, tc := range []string{"changed", "new question", "unknown ID", "missing result", "new user text", "missing Agent", "worker running", "agent failed", "different session"} {
		t.Run(tc, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Classifier.Enabled = false
			g.Config.Cooperation.ExecutionCheckpoint = "handoff"
			first := writeCall("old", "Example.java")
			emitBatch(t, g, "task", CoordinatorModel, appendPricingRequest, true, false, first)
			if executionEvent(t, g, first) != "deny" {
				t.Fatal("first pause missing")
			}
			next := writeCall("new", "Example.java")
			extra := ""
			switch tc {
			case "changed":
				next.Input = json.RawMessage(`{"file_path":"Example.java","new_string":"other"}`)
			case "unknown ID":
				first.Call = "unknown"
			case "new user text":
				extra = "继续由你自己改"
			case "worker running":
				coopHook(t, g, "session", "task", "agent", "executor", "SubagentStart", "")
			case "agent failed":
				_, err := s.db.Exec(`INSERT INTO cooperation_batch_calls VALUES('session','launch','Agent',(SELECT request FROM execution_calls WHERE call='old'),'executor_failed')`)
				if err != nil {
					t.Fatal(err)
				}
			}
			body := stepPayload(t, []batchEvent{first}, true, false, extra)
			switch tc {
			case "missing result":
				body = strings.Replace(body, `"tool_use_id":"old"`, `"tool_use_id":"other"`, 1)
			case "missing Agent":
				body = strings.Replace(body, `"name":"Agent"`, `"name":"Read"`, 1)
			}
			r := request(body)
			if tc == "new question" {
				r.Header.Set("x-claude-code-prompt-id", "new-question")
			}
			if tc == "different session" {
				r.Header.Set("x-claude-code-session-id", "elsewhere")
			}
			emitBatchRequest(t, g, r, false, next)
			if rec := stepRecord(t, s); tc != "changed" && tc != "missing Agent" && tc != "agent failed" && rec.Decision.Reasons[0] == stepHandoff {
				t.Fatal(tc, "misattributed handoff")
			}
			if got := executionEvent(t, g, next); got == "deny" {
				t.Fatal(tc, "applied a stale pause")
			}
		})
	}
}

func TestScopedEditFailureAndFreshInstruction(t *testing.T) {
	for _, tc := range []string{"error", "new instruction", "missing", "mixed tools", "off"} {
		t.Run(tc, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Classifier.Enabled = false
			calls := []batchEvent{writeCall("a", "A.java")}
			if tc == "mixed tools" {
				calls = append(calls, batchEvent{Session: "session", Prompt: "task", Tool: "Bash", Call: "b", Event: "PreToolUse"})
			}
			if tc == "off" {
				g.Config.Cooperation.ExecutionCheckpoint = "off"
			}
			emitBatch(t, g, "task", CoordinatorModel, appendPricingRequest, true, true, calls...)
			for _, e := range calls {
				executionEvent(t, g, e)
			}
			extra := ""
			if tc == "new instruction" {
				extra = "请设计架构"
			}
			if tc == "missing" {
				calls[0].Call = "missing"
			}
			emitBatchRequest(t, g, request(stepPayload(t, calls, tc == "error", false, extra)), false)
			r := stepRecord(t, s)
			if r.Decision.Recommended == "low" || (tc == "error" && r.Decision.Reasons[0] != "tool_error_signal") {
				t.Fatal(tc, r.Decision)
			}
		})
	}
}
