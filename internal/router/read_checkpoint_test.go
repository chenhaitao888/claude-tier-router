package router

import (
	"encoding/json"
	"strings"
	"testing"
)

func readCall(id, name, target string) batchEvent {
	arg := "file_path"
	if name == "Bash" {
		arg = "command"
	}
	if name == "Grep" || name == "Glob" {
		arg = "pattern"
	}
	raw, _ := json.Marshal(map[string]string{arg: target})
	return batchEvent{Session: "session", Prompt: "task", Event: "PreToolUse", Tool: name, Call: id, Input: raw}
}

func TestReadCheckpointDistinctBatchesAndRetries(t *testing.T) {
	for _, mode := range []string{"suggest", "handoff", "off"} {
		t.Run(mode, func(t *testing.T) {
			g, s, _ := lookupFixture(t)
			g.Config.Classifier.Enabled = false
			g.Config.Cooperation.ExecutionCheckpoint = mode
			fire := func(es ...batchEvent) { emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, true, es...) }
			first := readCall("one", "Read", "private-a")
			sibling := readCall("sibling", "Glob", "private-glob")
			fire(first, sibling)
			if executionEvent(t, g, first) == "deny" || executionEvent(t, g, sibling) == "deny" {
				t.Fatal("first reply paused")
			}
			retry := readCall("other-id", "Read", "private-a")
			fire(retry)
			if executionEvent(t, g, retry) != "" {
				t.Fatal("identical read counted twice")
			}
			next, parallel := readCall("two", "Grep", "private-symbol"), readCall("three", "Read", "private-b")
			fire(next, parallel)
			wrong := next
			wrong.Prompt = "unrelated"
			if executionEvent(t, g, wrong) != "" {
				t.Fatal("cross-prompt read")
			}
			got := executionEvent(t, g, next)
			repeated, other := executionEvent(t, g, next), executionEvent(t, g, parallel)
			switch mode {
			case "handoff":
				if got != "deny" || repeated != "deny" || other != "deny" {
					t.Fatal(got, repeated, other)
				}
			case "suggest":
				if got != evidenceHint || repeated != "" || other != "" {
					t.Fatal(got, repeated, other)
				}
			case "off":
				if got != "" || repeated != "" || other != "" {
					t.Fatal("disabled")
				}
			}
			later := readCall("later", "Read", "private-b")
			if mode == "handoff" {
				emitBatchRequest(t, g, request(stepPayload(t, []batchEvent{next, parallel}, true, true, "")), false, later)
				if rec := stepRecord(t, s); rec.Decision.Reasons[0] != stepReadHandoff {
					t.Fatal(rec.Decision)
				}
			} else {
				fire(later)
			}
			if executionEvent(t, g, later) != "" {
				t.Fatal("next response could not proceed")
			}
			tasks, err := s.Tasks(g.Config, 10)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "off" && !strings.Contains(strings.Join(tasks.Tasks[0].ExecutionSignals, ","), "read_"+mode) {
				t.Fatal(tasks.Tasks[0])
			}
			var signals string
			if err := s.db.QueryRow("SELECT COALESCE(group_concat(signal),'') FROM execution_calls").Scan(&signals); err != nil || strings.Contains(signals, "private-") {
				t.Fatal("raw arguments in ledger", err)
			}
		})
	}
}

func TestReadCheckpointShellIsProbeOnly(t *testing.T) {
	for _, cmd := range []string{"ls -la docs | head -50; wc -c docs/plan.md", "git push", "python -c 'print(1)'", "ls; rm example", "cat a > b", "sort -o out file", "uniq input output"} {
		g, _, _ := lookupFixture(t)
		g.Config.Cooperation.ExecutionCheckpoint = "handoff"
		first := readCall("cmd", "Bash", cmd)
		next := readCall("read", "Read", "plan.md")
		emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, false, first)
		if executionEvent(t, g, first) == "deny" {
			t.Fatal("Bash denied", cmd)
		}
		emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, false, next)
		if got := executionEvent(t, g, next); (got == "deny") != strings.HasPrefix(cmd, "ls -la") {
			t.Fatal(cmd, got)
		}
	}
}

func TestReadCheckpointAcceptedLookup(t *testing.T) {
	for _, mode := range []string{"suggest", "handoff"} {
		g, s, _ := lookupFixture(t)
		g.Config.Cooperation.ExecutionCheckpoint = mode
		e := readCall("only", "Read", "a.csv")
		emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, true, e)
		if _, err := s.db.Exec("UPDATE records SET payload=json_set(payload,'$.cooperation.lookup_eligible',json('true')) WHERE prompt='task'"); err != nil {
			t.Fatal(err)
		}
		got := executionEvent(t, g, e)
		if mode == "suggest" && (got != lookupHint || strings.Contains(got, "local.")) {
			t.Fatal(got)
		}
		if mode == "handoff" && got != "deny" {
			t.Fatal("missed first lookup")
		}
	}
}

func TestReadCheckpointRespectsToolHandoffAndKeepsFirstHint(t *testing.T) {
	g, _, _ := lookupFixture(t)
	g.Config.Cooperation.ExecutionCheckpoint = "handoff"
	g.Config.Cooperation.BatchTools = map[string]string{"Read": "handoff"}
	for i, name := range []string{"first", "second", "third"} {
		e := readCall(name, "Read", name+".go")
		emitBatch(t, g, "task", CoordinatorModel, "分析架构", true, false, e)
		hint := executionEvent(t, g, e)
		if (i == 0 && hint != planHint) || (i != 0 && hint != "") {
			t.Fatal("unexpected generic pause or missing plan hint", i, hint)
		}
		if got := batchHook(t, g, e); (got == "handoff") != (i == 1) {
			t.Fatal("only the configured batch rule should pause", i, got)
		}
	}
}
