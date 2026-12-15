package router

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

type Gateway struct {
	jev          *jevObserver
	Config       Config
	RunID        string
	StartedAt    time.Time
	Store        *Store
	Engine       *Engine
	Client       *http.Client
	streamClient *http.Client
	Logger       *log.Logger
	Runtime      http.Handler // optional lifecycle control; same local-origin checks apply
}

func NewGateway(c Config, s *Store) *Gateway {
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second,
		MaxIdleConns: 32, DisableCompression: true,
	}
	// Non-streaming providers may send their headers only after generation.
	stream := transport.Clone()
	stream.ResponseHeaderTimeout = time.Minute
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Gateway{
		jev: newJevObserver(c.Jev.Enabled), Config: c, RunID: newID(), StartedAt: time.Now().UTC(),
		Store: s, Engine: NewEngine(), Logger: log.Default(),
		Client:       &http.Client{Transport: transport, CheckRedirect: noRedirect},
		streamClient: &http.Client{Transport: stream, CheckRedirect: noRedirect},
	}
}
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func (g *Gateway) logError(message string) { g.Logger.Print(message) }

// Claude Code retries 409 and 5xx with backoff. Router-generated errors are
// deterministic, except a failed upstream transport (502) or ledger (503).
// Other 4xx, including the 400 that triggers compaction, are never retried.
func noRetry(w http.ResponseWriter, status int) {
	if status == http.StatusConflict || (status >= 500 && status != http.StatusBadGateway && status != http.StatusServiceUnavailable) {
		w.Header().Set("x-should-retry", "false")
	}
}
func errorJSON(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	noRetry(w, status)
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": "api_error", "message": message}})
}
func jsonResponse(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == "/healthz" {
		jsonResponse(w, map[string]string{"status": "ok"})
		return
	}
	if r.URL.Path == "/" && r.Method == "GET" {
		g.dashboard(w, r)
		return
	}
	if !localRequest(r) {
		errorJSON(w, 403, "local same-origin requests only")
		return
	}
	if g.Runtime != nil && (r.URL.Path == "/api/runtime" || strings.HasPrefix(r.URL.Path, "/api/runtime/")) {
		g.Runtime.ServeHTTP(w, r)
		return
	}
	switch {
	case r.Method == "POST" && r.URL.Path == "/api/cooperation/events":
		g.cooperationEvent(w, r)
	case r.Method == "POST" && r.URL.Path == ExecutionHookPath:
		g.executionHook(w, r)
	case r.Method == "POST" && r.URL.Path == DelegationHookPath:
		g.delegationHook(w, r)
	case r.Method == "POST" && r.URL.Path == QuestionReviewHookPath:
		g.questionReviewHook(w, r)
	case r.Method == "POST" && r.URL.Path == "/v1/messages":
		g.messages(w, r)
	case r.Method == "POST" && r.URL.Path == "/v1/messages/count_tokens":
		errorJSON(w, 501, "token counting is not implemented; client may estimate locally")
	case r.Method == "HEAD" && r.URL.Path == "/api/hello":
		w.WriteHeader(http.StatusOK)
	case r.Method == "GET" && (r.URL.Path == "/api/records" || r.URL.Path == "/api/tasks" || r.URL.Path == "/api/task-records"):
		g.listPage(w, r)
	case r.Method == "POST" && r.URL.Path == "/api/task-title":
		var label TaskLabel
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		d.DisallowUnknownFields()
		if d.Decode(&label) != nil || d.Decode(new(any)) != io.EOF {
			errorJSON(w, 400, "invalid task title")
			return
		}
		label.Source = "manual"
		label.Truncated = false
		if err := g.Store.SaveTaskLabel(label, true); err != nil {
			errorJSON(w, 400, err.Error())
			return
		}
		jsonResponse(w, map[string]bool{"saved": true})
	case r.Method == "GET" && r.URL.Path == "/api/jev-comparisons":
		g.jevComparisons(w, r)
	case r.Method == "POST" && r.URL.Path == "/api/jev-label":
		g.jevLabel(w, r)
	case r.Method == "GET" && r.URL.Path == "/api/summary":
		v, err := g.Store.Summary(g.Config)
		if err != nil {
			errorJSON(w, 500, "could not read summary")
			return
		}
		jsonResponse(w, v)
	case r.Method == "GET" && r.URL.Path == "/api/routing-health":
		g.routingHealth(w, r)
	case r.Method == "GET" && r.URL.Path == "/api/feedback":
		v, err := g.Store.FeedbackViews()
		if err != nil {
			errorJSON(w, 500, "could not read feedback")
			return
		}
		jsonResponse(w, v)
	case r.Method == "GET" && r.URL.Path == "/api/rubrics":
		jsonResponse(w, QualityRubrics())
	case r.Method == "POST" && r.URL.Path == "/api/feedback":
		var f Feedback
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 24<<10))
		d.DisallowUnknownFields()
		if d.Decode(&f) != nil || d.Decode(new(any)) != io.EOF {
			errorJSON(w, 400, "invalid feedback")
			return
		}
		if err := g.Store.Feedback(f); err != nil {
			errorJSON(w, 400, err.Error())
			return
		}
		jsonResponse(w, map[string]bool{"saved": true})
	case r.Method == "GET" && r.URL.Path == "/api/info":
		jsonResponse(w, map[string]any{"mode": g.Config.Mode, "policy_version": g.Config.Policy.Version, "routing_version": RoutingVersion, "allow_text_switch": g.Config.Policy.AllowTextSwitch, "classifier_enabled": g.Config.Classifier.Enabled, "jev_enabled": g.Config.Jev.Enabled, "high_model": g.Config.High.Model, "low_model": g.Config.Low.Model, "exchange_rate": g.Config.Policy.ExchangeRate, "task_summaries_enabled": g.Config.StoreTaskSummaries, "task_summary_chars": TaskSummaryChars, "dashboard_version": RoutingVersion, "flash_followups": g.Config.Cooperation.FlashFollowups, "worker_auxiliary_routing": g.Config.Cooperation.WorkerAuxiliaryRouting, "run_id": g.RunID, "started_at": g.StartedAt, "cooperation_supported": true, "cooperation_default": g.Config.Cooperation.Enabled, "max_executor_requests": g.Config.Cooperation.ExecutorLimit(), "execution_checkpoint": g.Config.Cooperation.CheckpointMode()})
	default:
		errorJSON(w, 404, "endpoint not found")
	}
}
func upstream(ctx context.Context, client *http.Client, p Provider, path, query string, body []byte, headers http.Header) (*http.Response, error) {
	endpoint := p.Endpoint(path)
	if query != "" {
		endpoint += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, vs := range headers {
		lower := strings.ToLower(k)
		if strings.HasPrefix(lower, "anthropic-") || strings.HasPrefix(lower, "x-claude-code-") {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	if req.Header.Get("anthropic-version") == "" {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	if p.Auth == "bearer" {
		req.Header.Set("Authorization", "Bearer "+p.Key())
	} else {
		req.Header.Set("x-api-key", p.Key())
	}
	return client.Do(req)
}
func (g *Gateway) messages(w http.ResponseWriter, httpReq *http.Request) {
	started := time.Now()
	id := newID()
	body, err := io.ReadAll(http.MaxBytesReader(w, httpReq.Body, 32<<20))
	if err != nil {
		errorJSON(w, 413, "request exceeds limit or cannot be read")
		return
	}
	// Auto and shadow assign image inputs to high. Fixed low uses its own profile.
	vision := g.Config.Provider(g.Config.Mode).imageResolution()
	req, err := parseRequest(body, vision)
	if err != nil {
		errorJSON(w, 400, err.Error())
		return
	}
	session := httpReq.Header.Get("x-claude-code-session-id")
	if session == "" {
		session = httpReq.Header.Get("x-router-session-id")
	}
	if session == "" {
		session = "unattributed-" + id
	}
	prompt := httpReq.Header.Get("x-claude-code-prompt-id")
	agent := httpReq.Header.Get("x-claude-code-agent-id")
	class := httpReq.Header.Get("x-claude-code-request-class")
	if class == "" {
		class = "main"
	}
	req.RequestClass = class
	if len(session) > 200 || len(prompt) > 200 || len(agent) > 200 || len(class) > 100 {
		errorJSON(w, 400, "invalid attribution identifiers")
		return
	}
	rec := Record{ID: id, RunID: g.RunID, Kind: "inference", Session: session, Prompt: prompt, Agent: agent, Class: class, Started: started, Mode: g.Config.Mode, Policy: g.Config.Policy.Version, CostStatus: "in_progress"}
	if err := g.identifyCooperation(&req, &rec); err != nil {
		rec.Error, rec.HTTPStatus, rec.CostStatus = "cooperation_identity_invalid", 409, "not_dispatched"
		if g.Store.Save(rec) != nil {
			errorJSON(w, 503, "request ledger unavailable")
			return
		}
		errorJSON(w, 409, err.Error())
		return
	}
	routingClass := class
	// Compaction continues its owner's branch: the main session, or any subagent
	// (cooperative worker or ordinary) identified by its agent ID.
	if routingClass == "compaction" {
		routingClass = "main"
		if agent != "" {
			routingClass = "subagent"
		}
	}
	branchKey := session + "\x00" + agent + "\x00" + routingClass
	if class == "auxiliary" {
		rec.AuxiliaryKind = auxiliaryKind(rec, req.MaxTokens)
		branchKey += "\x00" + prompt
	}
	b, release := g.Engine.Acquire(branchKey)
	defer release()
	if httpReq.Context().Err() != nil {
		return
	}
	if req.CooperationRole == "coordinator" {
		rec.ReviewerHandback = req.ReviewerHandback
		rec.HandbackAgents = req.HandbackAgents
		if len(g.Config.Cooperation.batchTools()) != 0 || g.Config.lockedReviewEnabled() || g.Config.Cooperation.ExecutionCheckpoint != "off" {
			available := hasAgentTool(req.Fields["tools"])
			rec.Cooperation.AgentToolAvailable = &available
		}
	}
	if err = g.Store.startRequest(rec, req.ContinuationCalls); err != nil {
		errorJSON(w, 503, "request ledger unavailable")
		return
	}
	if g.Config.StoreTaskSummaries && rec.Class == "main" && rec.Agent == "" && rec.Prompt != "" && req.CurrentUserText != "" && rec.ReviewerHandback == "" {
		if err := g.Store.SaveTaskLabel(TaskLabel{Session: rec.Session, Prompt: rec.Prompt, Title: req.CurrentUserText, Source: "request"}, false); err != nil {
			g.logError("failed to save task summary")
		}
	}
	defer func() {
		rec.DurationMS = time.Since(started).Milliseconds()
		if rec.Actual != "" {
			rec.FinalizeCost()
			if rec.Model != g.Config.Provider(rec.Actual).Model {
				rec.CostUSD = nil
				rec.CostAmount = nil
				rec.CostStatus = "reported_model_differs_from_price_model"
			}
		}
		if g.Store.Save(rec) != nil {
			g.logError("failed to persist inference result")
		}
	}()
	// The first handback may have acquired its owner in startRequest.
	if req.CooperationRole == "coordinator" {
		if err = g.Store.coordinatorFollowup(&req, &rec); err != nil {
			rec.HTTPStatus, rec.Error, rec.CostStatus = 503, "cooperation_ledger_unavailable", "not_dispatched"
			errorJSON(w, 503, "cooperation ledger unavailable")
			return
		}
	}
	if rec.Cooperation != nil && rec.Cooperation.Role != "coordinator" {
		rec.Decision = g.cooperationDecision(req, rec, b)
	} else if origin := g.auxiliaryOrigin(req, rec, b); origin != "" {
		rec.AuxiliaryOrigin = origin
		rec.Decision = g.workerAuxiliaryDecision(req, origin)
	} else {
		if req.CooperationRole == "coordinator" && g.Config.Cooperation.CheckpointMode() != "off" {
			req.ExecutionStep = g.Store.executionStep(req, rec)
		}
		lockedReview := req.CooperationRole == "coordinator" && req.Protected && !req.ComplexContent && g.Config.lockedReviewEnabled()
		if b.Current == "" && lockedReview && req.CooperationDelegated && !req.ExecutorReturned {
			// An independent reviewer does not own the main conversation.
			// Restore the review lock before checking for a coordination override.
			prior, err := g.Store.questionReview(rec.Session, rec.Prompt)
			if err != nil {
				g.logError("could not verify prior review for resumed conversation")
			}
			req.KeepLowReviewHistory = err != nil || (prior.needsReviewer() && !prior.HighParent)
		}
		decisionBranch := g.mainDecisionBranch(httpReq.Context(), req, &rec, b)
		tier, reason, confidence := Rule(req)
		classified := false
		skip := classifierSkip(g.Config, req, decisionBranch, tier)
		var questionReview, freshAssessment *QuestionReview
		reused := false
		if req.CooperationRole == "coordinator" && decisionBranch.Current == "high" && skip != "" {
			freshAssessment = g.assessHighParent(httpReq.Context(), req, &rec)
		}
		if lockedReview && decisionBranch.Current == "low" {
			if skip == "protected_history_requires_same_model" {
				questionReview, classified = g.reassessLockedQuestion(httpReq.Context(), req, rec, false)
			} else {
				questionReview, _ = g.Store.questionReview(rec.Session, rec.Prompt)
			}
			if questionReview != nil && questionReview.HighParent {
				questionReview = nil
			}
			if questionReview.needsReviewer() && !req.ExecutorReturned {
				// The reviewer uses its own high-tier branch. Its return must
				// not trigger the ordinary thinking override on this parent.
				// An executor's return is ordinary coordination and still may.
				req.KeepLowReviewHistory = true
				skip = classifierSkip(g.Config, req, decisionBranch, tier)
			}
			// Other fresh signals (failed tools, images, explicit complexity or a
			// delegated next step) keep their own recommendation on later turns.
			reused = !classified && req.ExecutionStep == "" && questionReview != nil && questionReview.Reason != "pending" &&
				skip == "protected_history_requires_same_model" && !req.CooperationDelegated && (tier == "" || tier == "low")
			if classified || reused {
				tier, reason, confidence = questionReview.Tier, questionReview.Reason, questionReview.Confidence
			}
		}
		if skip == "" && !classified {
			if origin := g.periodicWorkerTier(req, rec); origin != "" {
				tier, reason, confidence = origin, "worker_auxiliary_route", 1
				skip = reason
			} else if rec.Class == "auxiliary" && g.Config.Mode == "auto" && !strings.HasPrefix(rec.Session, "unattributed-") {
				tier, reason, confidence, classified = g.auxiliaryClassification(httpReq.Context(), rec, req, b)
				if !classified {
					skip = "auxiliary_vote_reused"
				}
			} else {
				tier, reason, confidence = g.classify(httpReq.Context(), rec, req)
				classified = true
			}
		}
		rec.Decision = Decide(g.Config, req, decisionBranch, tier, reason, confidence)
		rec.Decision.ClassifierSkipReason = skip
		if classified {
			rec.Decision.Classifier = "low_model"
			rec.Decision.ClassifierSkipReason = ""
		} else if skip == "auxiliary_vote_reused" {
			rec.Decision.Classifier = "auxiliary_cache"
			rec.Decision.Reasons = append(rec.Decision.Reasons, skip)
		} else if reused {
			rec.Decision.Classifier = "question_review_cache"
			rec.Decision.Reasons = append(rec.Decision.Reasons, "locked_question_assessment_reused")
		}
		if questionReview.needsReviewer() && rec.Decision.Selected == "low" && rec.Decision.Error == "" &&
			rec.Decision.SwitchBlockedReason == "protected_history_requires_same_model" && rec.Cooperation.AgentToolAvailable != nil && *rec.Cooperation.AgentToolAvailable {
			rec.Cooperation.LockedReviewEligible = true
		}
		if req.CooperationDelegated && (reason == "cooperation_format_results" || reason == "cooperation_write_approved") {
			rec.Cooperation.Stage = "delivery"
		}
		if rec.Cooperation != nil && rec.Decision.Selected == "low" && !req.CooperationDelegated {
			rec.Cooperation.Stage = "direct"
		}
		if (freshAssessment != nil || req.ReviewerHandback != "" && decisionBranch.Current == "high") && rec.Decision.Error == "" && rec.Decision.Selected == "high" {
			if g.tryTextFollowup(w, httpReq, req, &rec, freshAssessment) {
				return
			}
			// A declined attempt has its own record. Keep the original
			// request and protected branch for the parent dispatch.
			id, started = rec.ID, rec.Started
		}
		g.observeJev(req, rec.ID, tier, reason, classified)
	}
	if rec.Decision.Error != "" {
		status, kind, message := decisionAPIError(rec.Decision)
		rec.HTTPStatus = status
		rec.Error = rec.Decision.Error
		rec.CostStatus = "not_dispatched"
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Router-Request-Id", id)
		noRetry(w, status)
		if rec.Error == "cooperation_executor_budget" {
			w.Header().Set("x-should-retry", "false")
			if err := g.Store.finishExhaustedExecutor(rec); err != nil {
				g.logError("failed to record exhausted executor")
			}
		}
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}, "router_error": rec.Error, "context_budget": rec.Decision.ContextBudget})
		return
	}
	rec.Actual = rec.Decision.Selected
	p := g.Config.Provider(rec.Actual)
	rec.Model = p.Model
	if rec.Class == "main" && rec.Agent == "" {
		rec.HistoryProviderID = p.historyIdentity()
	}
	rec.PricedAt = time.Now()
	rec.Prices, rec.PricePeriod = p.Prices.At(rec.PricedAt)
	outgoing, err := ReplaceModel(body, p.Model)
	if err != nil {
		rec.Error = "request_mapping_error"
		errorJSON(w, 400, rec.Error)
		return
	}
	// Persist the decision before spending on the selected provider.
	if g.Store.Save(rec) != nil {
		rec.Error = "ledger_unavailable"
		errorJSON(w, 503, rec.Error)
		return
	}
	ctx, cancel := context.WithTimeout(httpReq.Context(), 30*time.Minute)
	defer cancel()
	client := g.Client
	if req.Stream {
		client = g.streamClient
	}
	resp, err := upstream(ctx, client, p, "/v1/messages", httpReq.URL.RawQuery, outgoing, httpReq.Header)
	if err != nil {
		rec.Error = "upstream_transport_error"
		if httpReq.Context().Err() != nil {
			rec.Error = "client_canceled" // the user interrupted, not a provider failure
		}
		rec.HTTPStatus = 502
		errorJSON(w, 502, rec.Error)
		return
	}
	defer resp.Body.Close()
	rec.HTTPStatus = resp.StatusCode
	for k, vs := range resp.Header {
		lower := strings.ToLower(k)
		if lower == "content-type" || lower == "retry-after" || lower == "x-should-retry" || lower == "request-id" || lower == "content-encoding" || strings.HasPrefix(lower, "anthropic-") {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
	}
	w.Header().Set("X-Router-Request-Id", id)
	w.WriteHeader(resp.StatusCode)
	stream := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	var obs observer
	if resp.StatusCode == http.StatusOK && rec.Class == "main" && rec.Agent == "" && rec.Prompt != "" && !strings.HasPrefix(rec.Session, "unattributed-") {
		obs.observeTool = func(call, tool string) {
			cooperative := rec.Cooperation != nil && rec.Cooperation.AgentToolAvailable != nil
			observable := backgroundTool(tool) ||
				(cooperative && g.Config.Cooperation.batchMode(tool) != "") ||
				(cooperative && rec.Cooperation.LockedReviewEligible && questionReviewTool(tool))
			if !observable {
				return
			}
			if err := g.Store.bindDelegationTool(rec, call, tool); err != nil {
				g.logError("could not bind delegation tool call to its prompt")
			}
		}
	}
	if resp.StatusCode == http.StatusOK && rec.Cooperation != nil {
		previous := obs.observeTool
		obs.observeTool = func(call, tool string) {
			if previous != nil {
				previous(call, tool)
			}
			if tool == "ListAgents" && rec.Cooperation.Role == "coordinator" {
				rec.Cooperation.StatusPoll = true
			}
			if g.trackExecutionCall(rec, tool) {
				if err := g.Store.bindExecutionCall(rec, call, tool); err != nil {
					g.logError("failed to bind execution checkpoint")
				}
			}
		}
	}
	var capture bytes.Buffer
	captureOverflow := false
	buf := make([]byte, 16<<10)
	first := true
	readOK := true
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if first {
				rec.FirstByteMS = time.Since(started).Milliseconds()
				first = false
			}
			if stream {
				obs.Feed(buf[:n])
			} else if capture.Len()+n <= 32<<20 {
				capture.Write(buf[:n])
			} else {
				captureOverflow = true
			}
			if _, err = w.Write(buf[:n]); err != nil {
				rec.Error = "client_write_error"
				readOK = false
				break
			}
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				rec.Error = "upstream_read_error"
				if httpReq.Context().Err() != nil {
					rec.Error = "client_canceled"
				}
				readOK = false
			}
			break
		}
	}
	if stream {
		rec.Usage = obs.Usage
		rec.StopReason = obs.StopReason
		rec.Complete = readOK && resp.StatusCode == 200 && obs.Complete()
		if obs.StreamError {
			rec.Error = "upstream_stream_error"
		} else if !rec.Complete && rec.Error == "" {
			rec.Error = "incomplete_stream"
		}
		if obs.Model != "" {
			rec.Model = obs.Model
		}
	} else if !captureOverflow {
		var msg struct {
			Type       string          `json:"type"`
			Model      string          `json:"model"`
			Usage      json.RawMessage `json:"usage"`
			StopReason *string         `json:"stop_reason"`
			Content    []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content"`
		}
		if json.Unmarshal(capture.Bytes(), &msg) == nil {
			if obs.observeTool != nil {
				for _, block := range msg.Content {
					if block.Type == "tool_use" {
						obs.observeTool(block.ID, block.Name)
					}
				}
			}
			if msg.StopReason != nil {
				rec.StopReason = *msg.StopReason
			}
			usageErr := rec.Usage.Merge(msg.Usage)
			rec.Complete = readOK && resp.StatusCode == 200 && msg.Type == "message" && msg.StopReason != nil && usageErr == nil
			if msg.Model != "" {
				rec.Model = msg.Model
			}
		}
		if !rec.Complete && rec.Error == "" {
			rec.Error = "upstream_error_or_incomplete_response"
		}
	} else {
		rec.Error = "response_observation_limit"
	}
	if resp.StatusCode == 200 && rec.AuxiliaryOrigin == "" {
		rec.CacheObservation = Observe(b, req, p, rec.Actual, rec.Usage, rec.PricedAt, rec.Complete && rec.Model == p.Model)
	}
}
