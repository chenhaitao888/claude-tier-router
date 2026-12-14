#!/usr/bin/env python3
"""Real Claude Code + Router, synthetic tools/data, loopback model only.

Build bin/router first. No API keys or paid models are used. A deterministic
provider exercises the integration; this does not evaluate model quality.
Artifacts are written to a fresh temporary directory, never the user's project.
"""
import http.server
import json
import os
import pathlib
import shutil
import signal
import sqlite3
import subprocess
import tempfile
import threading
import time

REPO = pathlib.Path(__file__).resolve().parents[1]


def run_case(case):
    locked = case in ("locked-review", "locked-stop")
    followup = case in ("flash-followup", "flash-fallback")
    root = pathlib.Path(tempfile.mkdtemp(prefix="router-cooperation-" + case + "-"))
    work = root / "work"
    work.mkdir()
    if case in ("batch", "batch-low"):
        (work / "first.txt").write_text("first-probe-evidence")
        (work / "second.txt").write_text("worker-only-evidence")
    elif case == "lookup":
        (work / "tables.csv").write_text("metric,table\ninquiry,inquiry_events\nappend,append_events\n")
    elif case == "document":
        (work / "data.csv").write_text("value\n1\n2\n3\n")
    else:
        (work / "go.mod").write_text("module fixture\n\ngo 1.23.0\n")
        if case != "first-write":
            (work / "calc.go").write_text("package fixture\n\nfunc Add(a, b int) int { return a - b }\n")
        (work / "calc_test.go").write_text('package fixture\nimport "testing"\nfunc TestAdd(t *testing.T) { if Add(2,3)!=5 { t.Fatal("wrong sum") } }\n')
    cc = root / "cc"
    cc.mkdir()
    (cc / ".claude.json").write_text(json.dumps({"hasCompletedOnboarding": True, "theme": "dark", "projects": {str(work): {"hasTrustDialogAccepted": True}}}))
    state = {"requests": [], "main": 0, "execution": 0, "review": 0}

    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_POST(self):
            if "/v1/messages" not in self.path or "count_tokens" in self.path:
                self.send_error(404)
                return
            body = json.loads(self.rfile.read(int(self.headers.get("content-length", 0))))
            cls = self.headers.get("x-claude-code-request-class", "")
            agent = self.headers.get("x-claude-code-agent-id", "")
            state["requests"].append({"model": body["model"], "class": cls, "agent": agent})

            def tool(name, args):
                return [{"type": "tool_use", "id": "fixture_tool_" + str(len(state["requests"])), "name": name, "input": args}], "tool_use"

            def text(value):
                return [{"type": "text", "text": value}], "end_turn"

            def tool_result(number):
                # Claude may append the hook context after the actual tool result.
                for msg in body["messages"]:
                    if msg["role"] != "user" or not isinstance(msg["content"], list):
                        continue
                    for block in msg["content"]:
                        if block.get("type") == "tool_result" and block.get("tool_use_id") == f"fixture_tool_{number}":
                            return block
                return {}

            if (locked or followup) and not cls and "Classify the next coding-agent inference" in str(body.get("system", "")):
                if followup:
                    content, stop = text('{"tier":"low","reason":"simple","confidence":0.95}')
                else:
                    content, stop = text('{"tier":"high","reason":"complex","confidence":0.95}')
            elif followup and not cls and body["model"] == "fixture-low":
                projected = json.loads(body["messages"][0]["content"])
                state["isolated"] = (projected["operation"] == "fact" and not body.get("tools")
                                     and "fixture-signature" not in json.dumps(body)
                                     and "P1: 60" in json.dumps(projected))
                if case == "flash-followup":
                    content, stop = text('{"status":"answer","answer":"Flash fixture answer: P1 60, P2 3."}')
                else:
                    content, stop = text('{"status":"need_context"}')
            elif cls in ("auxiliary", "compaction"):
                content, stop = text("OK")
            elif agent and body["model"] == "fixture-low":
                state["execution"] += 1
                n = state["execution"]
                if case == "needs-design":
                    content, stop = text('{"status":"needs_design","open_questions":["missing denominator"],"evidence":[],"checks":[],"artifacts":[]}')
                elif n == 1:
                    filename = {"document": "data.csv", "lookup": "tables.csv", "code": "calc.go", "batch": "second.txt"}[case]
                    content, stop = tool("Read", {"file_path": str(work / filename)})
                elif case == "batch":
                    result = tool_result(4)
                    state["worker_read"] = not result.get("is_error") and "worker-only-evidence" in json.dumps(result.get("content"))
                    content, stop = text('{"status":"completed","evidence":["second file read"],"checks":["both inputs accounted for"],"open_questions":[]}')
                elif case == "lookup":
                    state["budget_hint"] = "Router executor budget: 1 of 2" in json.dumps(body["messages"])
                    content, stop = text('{"status":"completed","evidence":["tables.csv: inquiry_events, append_events"],"checks":["verified both mappings"],"open_questions":[]}')
                elif n == 2 and case == "document":
                    content, stop = tool("Write", {"file_path": str(work / "report.md"), "content": "# Report\nRows: 3\nTotal: 6\n"})
                elif n == 2:
                    content, stop = tool("Edit", {"file_path": str(work / "calc.go"), "old_string": "return a - b", "new_string": "return a + b"})
                elif n == 3 and case == "code":
                    content, stop = tool("Bash", {"command": "go test ./...", "description": "Verify the synthetic Add fixture"})
                elif case == "document":
                    content, stop = text(json.dumps({"status":"needs_parent_write","open_questions":[],"drafts":[{"path":str(work / "report.md"),"content":"# Report\nRows: 3\nTotal: 6\n"}],"checks":["subagent report write refused; parent must save the draft"],"evidence":["3 rows, values 1,2,3"]}))
                else:
                    content, stop = text('{"status":"completed","artifacts":["fixture output"],"checks":["fixture checks"],"evidence":["synthetic evidence"],"open_questions":[]}')
            elif agent:
                state["review"] += 1
                if state["review"] == 1:
                    content, stop = tool("Read", {"file_path": str(work / ("report.md" if case == "document" else "calc.go"))})
                else:
                    content, stop = text('{"status":"passed","checks":["fixture artifact inspected"],"findings":[],"limitations":[]}')
            else:
                state["main"] += 1
                n = state["main"]
                if followup or case == "restart-resume":
                    if n == 1:
                        content, stop = text("P0: 46, P1: 60, P2: 3.")
                        content.insert(0, {"type": "thinking", "thinking": "Synthetic plan.", "signature": "fixture-signature"})
                    else:
                        state["signed_parent"] = "fixture-signature" in json.dumps(body["messages"])
                        content, stop = text("Parent fixture answer: P1 60, P2 3.")
                elif locked:
                    if n == 1:
                        content, stop = text("The fixture function is Add.")
                        content.insert(0, {"type": "thinking", "thinking": "Synthetic initial observation.", "signature": "fixture-signature"})
                    elif n == 2 and case == "locked-stop":
                        content, stop = text("Preliminary fixture conclusion.")
                    elif n == 2:
                        content, stop = tool("Read", {"file_path": str(work / "calc.go")})
                    elif n == 3 and "Router assessed this new question" in json.dumps(body["messages"]):
                        state["review_hint"] = True
                        content, stop = tool("Agent", {"description": "Check the timing judgment", "subagent_type": "router-reviewer", "prompt": "Router-Next: format_results\nReview whether the validation call adds a serial wait. Use the fixture evidence and report limitations.", "run_in_background": False})
                    else:
                        content, stop = text("Done with fixture evidence.")
                elif case == "first-write":
                    path = work / "calc.go"
                    if n == 2:
                        result = tool_result(1)
                        state["paused"] = result.get("is_error") and "Execution checkpoint" in json.dumps(result) and not path.exists()
                    if n == 3:
                        result = tool_result(2)
                        state["retry_paused"] = result.get("is_error") and "repeat a paused change" in json.dumps(result) and not path.exists()
                    if n <= 3:
                        content, stop = tool("Write", {"file_path": str(path), "content": "package fixture\n\nfunc Add(a, b int) int { return a + b }\n"})
                    elif n == 4:
                        content, stop = tool("Bash", {"command": "go test ./...", "description": "Verify fixture addition"})
                    else:
                        result = tool_result(4)
                        state["verified"] = result and not result.get("is_error") and "fixture" in json.dumps(result.get("content"))
                        content, stop = text("Fixture write complete.")
                elif case in ("batch", "batch-low") and n in (1, 2):
                    if n == 2:
                        result = tool_result(1)
                        state["probe_read"] = not result.get("is_error") and "first-probe-evidence" in json.dumps(result.get("content"))
                        if case == "batch":
                            state["plan_hint"] = "Reassess this goal" in json.dumps(body["messages"])
                    filename = "first.txt" if n == 1 else "second.txt"
                    content, stop = tool("Read", {"file_path": str(work / filename)})
                elif case == "batch-low":
                    result = tool_result(2)
                    state["parent_read"] = not result.get("is_error") and "worker-only-evidence" in json.dumps(result.get("content"))
                    state["hint_seen"] = "Continue mechanical batches" in json.dumps(body["messages"])
                    content, stop = text("Both files read under the agreed plan.")
                elif n == 1 or (case == "batch" and n == 3):
                    if case == "batch":
                        result = tool_result(2)
                        state["parent_denied"] = result.get("is_error") and "router-executor" in json.dumps(result) and "worker-only-evidence" not in json.dumps(result)
                    plan_for_retrieval = "Router-Next: write_approved" if case == "document" else "Router-Next: format_results"
                    content, stop = tool("Agent", {"description": "Execute bounded fixture contract", "subagent_type": "router-executor", "prompt": ("Router-Next: judgment" if case == "code" else plan_for_retrieval) + "\nExecute the approved fixture plan in " + str(work) + ". Read the input, write the specified artifact and verify it; stop for missing decisions. This is mechanical execution of a concurrency architecture document/code plan, not a new design task.", "run_in_background": False})
                elif n == 2 and case == "document":
                    content, stop = tool("Write", {"file_path":str(work / "report.md"),"content":"# Report\nRows: 3\nTotal: 6\n"})
                elif n == 2 and case == "code":
                    content, stop = tool("Agent", {"description": "Review fixture artifact", "subagent_type": "router-reviewer", "prompt": "Router-Next: format_results\nInspect the fixture artifact in " + str(work) + " against the contract: rows=3,total=6 for document; Add(2,3)=5 for code. Return your review JSON.", "run_in_background": False})
                else:
                    content, stop = text("Fixture complete; unresolved design reported." if case == "needs-design" else "Fixture complete.")
            usage = {"input_tokens": 5000, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0, "output_tokens": 50}
            msg = {"id": "msg_fixture_" + str(len(state["requests"])), "type": "message", "role": "assistant", "model": body["model"], "content": content, "stop_reason": stop, "stop_sequence": None, "usage": usage}
            self.send_response(200)
            if not body.get("stream"):
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(json.dumps(msg).encode())
                return
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            events = [{"type": "message_start", "message": {**msg, "content": [], "stop_reason": None, "usage": {**usage, "output_tokens": 0}}}]
            for i, block in enumerate(content):
                if block["type"] == "tool_use":
                    events.extend([{"type": "content_block_start", "index": i, "content_block": {**block, "input": {}}}, {"type": "content_block_delta", "index": i, "delta": {"type": "input_json_delta", "partial_json": json.dumps(block["input"])}}])
                elif block["type"] == "thinking":
                    events.extend([{"type": "content_block_start", "index": i, "content_block": {"type": "thinking", "thinking": ""}},
                                   {"type": "content_block_delta", "index": i, "delta": {"type": "thinking_delta", "thinking": block["thinking"]}},
                                   {"type": "content_block_delta", "index": i, "delta": {"type": "signature_delta", "signature": block["signature"]}}])
                else:
                    events.extend([{"type": "content_block_start", "index": i, "content_block": {"type": "text", "text": ""}}, {"type": "content_block_delta", "index": i, "delta": {"type": "text_delta", "text": block["text"]}}])
                events.append({"type": "content_block_stop", "index": i})
            events.extend([{"type": "message_delta", "delta": {"stop_reason": stop, "stop_sequence": None}, "usage": {"output_tokens": 50}}, {"type": "message_stop"}])
            for event in events:
                self.wfile.write(("event: " + event["type"] + "\ndata: " + json.dumps(event) + "\n\n").encode())
                self.wfile.flush()

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    config = json.loads((REPO / "config.example.json").read_text())
    config.update(listen="127.0.0.1:0", database=str(root / "router.db"), mode="auto")
    for key in ("high", "low"):
        config[key].update(base_url="http://127.0.0.1:" + str(server.server_port), model="fixture-" + key, api_key="fixture-local", context_tokens=1000000, prices=None)
    config["policy"]["allow_text_switch"] = True
    if case == "restart-resume":
        # A different reported model can make Claude drop thinking on resume.
        # Match the client alias so this case actually exercises the history lock.
        config["high"]["model"] = "router-coordinator"
    if case == "lookup":
        config["cooperation"]["max_executor_requests"] = 2
    if case in ("batch", "batch-low"):
        config.setdefault("cooperation", {})["batch_tools"] = {"Read": "handoff"}
    if case == "first-write":
        config["cooperation"].update(execution_checkpoint="handoff", batch_tools={"Write": "handoff"})
    if locked or followup:
        config["classifier"]["enabled"] = True
    if followup:
        config["cooperation"]["flash_followups"] = True
    path = root / "router.json"
    path.write_text(json.dumps(config))
    path.chmod(0o600)
    env = {k: os.environ[k] for k in ("PATH", "HOME", "USER", "SHELL", "TMPDIR") if k in os.environ}
    env.update(CLAUDE_CONFIG_DIR=str(cc), CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1", DISABLE_AUTOUPDATER="1", DISABLE_TELEMETRY="1", API_TIMEOUT_MS="10000", CLAUDE_CODE_MAX_RETRIES="0")
    question = "List the existing architecture table names." if case in ("lookup", "batch-low") else "Analyze the architecture fixture and delegate its bounded execution and review."
    if case == "first-write":
        question = "在现有架构中补上 Add 函数，运行定向测试。"
    args = [str(REPO / "bin/router"), "claude", "-config", str(path), "-cooperate", "--", "-p", question, "--tools", "Agent,Read,Write,Edit,Bash", "--allowedTools", "Agent,Read,Write,Edit,Bash(go test*)", "--strict-mcp-config", "--mcp-config", '{"mcpServers":{}}', "--output-format", "stream-json", "--verbose", "--debug-file", str(root / "debug.log")]
    proc = None
    try:
        if case == "restart-resume":
            # Start a real signed conversation and keep only its transcript and ledger.
            subprocess.run(args, cwd=work, env=env, stdin=subprocess.DEVNULL, capture_output=True, check=True, timeout=55)
            with sqlite3.connect(root / "router.db") as db:
                session, = db.execute("SELECT session FROM records WHERE kind='inference' AND json_extract(payload,'$.request_class')='main'").fetchone()
            subprocess.run([args[0], "stop", "-config", str(path)], env=env, capture_output=True, check=True, timeout=10)
            args[args.index(question)] = "请简要复述上次的结论，先不要改文件。"
            args.extend(["--resume", session])
        if locked or followup:
            args.remove(question)
            args.extend(["--input-format", "stream-json"])
            def user_message(text):
                return (json.dumps({"type": "user", "message": {"role": "user", "content": text}}) + "\n").encode()
            with (root / "first-turn.jsonl").open("w+b") as trace:
                proc = subprocess.Popen(args, cwd=work, env=env, stdin=subprocess.PIPE, stdout=trace, stderr=subprocess.PIPE, start_new_session=True)
                first = "Analyze the architecture plan." if followup else "Explain the fixture function."
                proc.stdin.write(user_message(first))
                proc.stdin.flush()
                deadline = time.monotonic() + 45
                while time.monotonic() < deadline:
                    if b'"type":"result"' in (root / "first-turn.jsonl").read_bytes():
                        break
                    if proc.poll() is not None:
                        raise RuntimeError("fixture client exited before second turn: " + str(root))
                    time.sleep(0.1)
                else:
                    raise RuntimeError("fixture first turn timed out: " + str(root))
                second = "那剩下两期是什么" if followup else "Does the added validation call run in series, and how much extra time could it add?"
                _, err = proc.communicate(user_message(second), timeout=55)
                out = (root / "first-turn.jsonl").read_bytes()
        else:
            proc = subprocess.Popen(args, cwd=work, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True)
            try:
                out, err = proc.communicate(timeout=55)
            except subprocess.TimeoutExpired:
                os.killpg(proc.pid, signal.SIGTERM)
                out, err = proc.communicate(timeout=6)
        (root / "output.txt").write_bytes(out + err)
        with sqlite3.connect(root / "router.db") as db:
            records = [json.loads(r[0]) for r in db.execute("SELECT payload FROM records ORDER BY started, id")]
            runs = [json.loads(r[0]) for r in db.execute("SELECT payload FROM cooperation_runs")]
        (root / "records.json").write_text(json.dumps(records, indent=2))
        (root / "runs.json").write_text(json.dumps(runs, indent=2))
        assert proc.returncode == 0, str(root)
        if case == "restart-resume":
            mains = [r for r in records if r["kind"] == "inference" and r["request_class"] == "main"]
            assert len(mains) == 2 and state.get("signed_parent"), (str(root), state)
            first, resumed = mains
            assert first["run_id"] != resumed["run_id"] and first["session_id"] == resumed["session_id"], str(root)
            assert resumed["restored_history_tier"] == resumed["actual_tier"] == first["actual_tier"] == "high", str(root)
            assert resumed["decision"]["switch_blocked_reason"] == "protected_history_requires_same_model", str(root)
            assert resumed["history_origin_request_id"] == first["id"] and resumed["http_status"] == 200, str(root)
            assert b"Parent fixture answer" in out, str(root)
            print(json.dumps({"case": case, "passed": True, "restored": resumed["restored_history_tier"]}), flush=True)
            return
        if followup:
            mains = [r for r in records if r["kind"] == "inference" and r["request_class"] == "main"]
            expected = ["high", "low"] if case == "flash-followup" else ["high", "low", "high"]
            assert [r["actual_tier"] for r in mains] == expected, (str(root), state)
            assert state.get("isolated") and sum(r["kind"] == "classifier" for r in records) == 1, (str(root), state)
            assert b"need_context" not in out and b'"status":"answer"' not in out, str(root)
            if case == "flash-followup":
                assert b"Flash fixture answer" in out and mains[-1]["cooperation"]["text_answer"] == "fact", str(root)
            else:
                assert state.get("signed_parent") and b"Parent fixture answer" in out, str(root)
                assert mains[-1]["parent_id"] == mains[1]["id"] and mains[-1]["prompt_id"] == mains[1]["prompt_id"], str(root)
            print(json.dumps({"case": case, "passed": True, "tiers": expected}), flush=True)
            return
        if locked:
            mains = [r for r in records if r["kind"] == "inference" and (r.get("cooperation") or {}).get("role") == "coordinator"]
            assert len({r["prompt_id"] for r in mains}) == 2, str(root)
            assert mains and all(r["actual_tier"] == "low" for r in mains), str(root)
            with sqlite3.connect(root / "router.db") as db:
                reviews = db.execute("SELECT tier,hinted,stop_nudge FROM question_reviews").fetchall()
            assert reviews == [("high", int(case == "locked-review"), int(case == "locked-stop"))] and state.get("review_hint"), (str(root), reviews)
            assert sum(r["kind"] == "classifier" and r["prompt_id"] == mains[-1]["prompt_id"] for r in records) == 1, str(root)
            assert any(r["actual_tier"] == "high" and (r.get("cooperation") or {}).get("role") == "reviewer" and r["prompt_id"] == mains[-1]["prompt_id"] for r in records), str(root)
            print(json.dumps({"case": case, "passed": True, "main": len(mains), "reviewer_calls": state["review"]}), flush=True)
            return
        assert records and len({(r["session_id"], r["prompt_id"]) for r in records}) == 1, str(root)
        coordinator = [r for r in records if r["cooperation"]["role"] == "coordinator"]
        if case == "lookup":
            assert state.get("budget_hint") and state["execution"] == 2, (str(root), state)
        if case == "first-write":
            assert all(state.get(k) for k in ("paused", "retry_paused", "verified")) and not runs, (str(root), state)
            assert [r["decision"]["reasons"][0] for r in coordinator[1:]] == [
                "cooperation_write_handoff", "cooperation_write_retry", "cooperation_check_edits", "cooperation_review_checks"
            ], str(root)
            assert [r["actual_tier"] for r in coordinator] == ["high", "high", "high", "low", "high"], str(root)
            subprocess.run(["go", "test", "./..."], cwd=work, check=True, capture_output=True)
            print(json.dumps({"case": case, "passed": True, "main": len(coordinator)}), flush=True)
            return
        if case == "batch":
            assert all(state.get(key) for key in ("plan_hint", "probe_read", "parent_denied", "worker_read")), (str(root), state)
        expected_tiers = {"batch-low": ["low", "low", "low"], "batch": ["high", "high", "high", "low"], "lookup": ["low", "low"], "document": ["high", "low", "low"], "code": ["high", "high", "low"], "needs-design": ["high", "high"]}
        assert [r["actual_tier"] for r in coordinator] == expected_tiers[case], (str(root), [(r["cooperation"], r["decision"]["reasons"]) for r in coordinator])
        assert all(r["actual_tier"] == ("low" if r["cooperation"]["role"] == "executor" else "high") for r in records if r["cooperation"]["role"] != "coordinator"), str(root)
        assert all(r["complete"] and r["kind"] == "inference" for r in records), str(root)
        if case == "batch-low":
            with sqlite3.connect(root / "router.db") as db:
                signals = db.execute("SELECT tool,state FROM cooperation_low_batches").fetchall()
            assert not runs and signals == [("Read", "review_hint")], (str(root), runs, signals)
            assert state.get("probe_read") and state.get("parent_read") and state.get("hint_seen"), (str(root), state)
            print(json.dumps({"case": case, "passed": True, "model_calls": len(records), "reviewer_calls": 0}), flush=True)
            return
        executor = next(r for r in runs if r["role"] == "executor")
        assert executor["status"] == {"needs-design":"needs_design","document":"needs_parent_write","code":"completed","lookup":"completed","batch":"completed"}[case], str(root)
        if case != "needs-design":
            if case == "code":
                assert next(r for r in runs if r["role"] == "reviewer")["status"] == "passed", str(root)
            if case == "document":
                assert (work / "report.md").read_text() == "# Report\nRows: 3\nTotal: 6\n", str(root)
            elif case == "code":
                subprocess.run(["go", "test", "./..."], cwd=work, check=True, capture_output=True)
        print(json.dumps({"case": case, "passed": True, "model_calls": len(records), "executor_calls": state["execution"], "artifacts": str(root)}), flush=True)
    finally:
        if proc is not None and proc.poll() is None:
            os.killpg(proc.pid, signal.SIGTERM)
            proc.wait(timeout=6)
        subprocess.run([str(REPO / "bin/router"), "stop", "-config", str(path), "-force"], env=env, capture_output=True, timeout=10)
        server.shutdown()
        server.server_close()


if __name__ == "__main__":
    if not shutil.which("claude") or not (REPO / "bin/router").exists():
        raise SystemExit("Install Claude Code and build bin/router first")
    for case_name in ("lookup", "document", "code", "needs-design", "batch", "batch-low", "first-write", "locked-review", "locked-stop", "flash-followup", "flash-fallback", "restart-resume"):
        run_case(case_name)
