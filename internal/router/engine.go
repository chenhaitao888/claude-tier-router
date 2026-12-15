package router

import (
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const RoutingVersion = "long-session-v2"

type Decision struct {
	RoutingVersion         string          `json:"routing_version,omitempty"`
	Recommended            string          `json:"recommended"`
	Proposed               string          `json:"proposed"`
	Selected               string          `json:"selected"`
	Reasons                []string        `json:"reasons"`
	Classifier             string          `json:"classifier"`
	Confidence             float64         `json:"confidence"`
	HighCost               *float64        `json:"estimated_high_usd"`
	LowCost                *float64        `json:"estimated_low_usd"`
	HighNativeCost         *float64        `json:"estimated_high_cost"`
	LowNativeCost          *float64        `json:"estimated_low_cost"`
	HighCurrency           string          `json:"estimated_high_currency"`
	LowCurrency            string          `json:"estimated_low_currency"`
	CostComparable         bool            `json:"cost_comparable"`
	HighCached             int             `json:"estimated_high_cached_tokens"`
	LowCached              int             `json:"estimated_low_cached_tokens"`
	HighCache              CacheDiagnostic `json:"high_cache_diagnostic"`
	LowCache               CacheDiagnostic `json:"low_cache_diagnostic"`
	SwitchAllowed          bool            `json:"switch_allowed"`
	SwitchBlockedReason    string          `json:"switch_blocked_reason,omitempty"`
	ClassifierSkipReason   string          `json:"classifier_skip_reason,omitempty"`
	TaskChars              int             `json:"task_chars"`
	TaskExtraction         string          `json:"task_extraction,omitempty"`
	ProtectionReasons      []string        `json:"protection_reasons,omitempty"`
	ComparisonCurrency     string          `json:"comparison_currency,omitempty"`
	ComparisonHigh         *float64        `json:"comparison_high_cost"`
	ComparisonLow          *float64        `json:"comparison_low_cost"`
	ExchangeRate           *ExchangeRate   `json:"exchange_rate_snapshot,omitempty"`
	CachePredictionVersion string          `json:"cache_prediction_version,omitempty"`
	ContextBudget          *ContextBudget  `json:"context_budget,omitempty"`
	Error                  string          `json:"error,omitempty"`
}
type cacheEntry struct {
	Prefix string
	Tokens int
	At     time.Time
}
type branch struct {
	auxiliaryVote auxiliaryVote
	mu            sync.Mutex
	Current       string
	Cache         map[string][]cacheEntry
	Shapes        map[string]map[string]string
	Last          time.Time
	refs          int
}
type Engine struct {
	mu       sync.Mutex
	branches map[string]*branch
}

func NewEngine() *Engine { return &Engine{branches: map[string]*branch{}} }
func (e *Engine) Acquire(key string) (*branch, func()) {
	e.mu.Lock()
	// Evict only to make room for a new branch, never the one being acquired.
	// One-shot auxiliary branches (keyed per prompt) go first: losing another
	// branch loses its model origin, and its next request fails as unknown.
	if _, ok := e.branches[key]; !ok && len(e.branches) >= 2048 {
		var oldest string
		var at time.Time
		oldestAux := false
		for k, b := range e.branches {
			aux := strings.Count(k, "\x00") > 2
			if b.refs == 0 && (oldest == "" || (aux && !oldestAux) || (aux == oldestAux && b.Last.Before(at))) {
				oldest, at, oldestAux = k, b.Last, aux
			}
		}
		if oldest != "" {
			delete(e.branches, oldest)
		}
	}
	b := e.branches[key]
	if b == nil {
		b = &branch{Cache: map[string][]cacheEntry{}}
		e.branches[key] = b
	}
	b.refs++
	e.mu.Unlock()
	b.mu.Lock()
	return b, func() { b.mu.Unlock(); e.mu.Lock(); b.refs--; b.Last = time.Now(); e.mu.Unlock() }
}
func Rule(r Request) (string, string, float64) {
	coordinator := r.CooperationRole == "coordinator"
	// A verified delivery step for this tool round is cheap even while a
	// hand-back is pending: it needs a matching executor receipt.
	if coordinator && r.CooperationDelegated && !r.ComplexContent && r.ToolFailureCount() == 0 {
		switch r.CooperationFollowup {
		case formatResults, writeApproved:
			return "low", "cooperation_" + r.CooperationFollowup, 1
		}
	}
	// The hand-back frame itself needs coordination regardless of hook order.
	// Pending reviewer work can extend this recommendation into later rounds.
	if coordinator && (r.ReviewerHandback != "" || r.PendingHandback) {
		return "high", "reviewer_handback_coordination", 1
	}
	if coordinator && r.CooperationDelegated {
		return "high", "cooperation_coordination", 1
	}
	if coordinator && r.ExecutionStep != "" {
		switch r.ExecutionStep {
		case stepHandoff, stepRetry, stepReadHandoff:
			return "high", r.ExecutionStep, 1
		case stepCheck:
			return "low", r.ExecutionStep, 0.8
		case stepReview:
			return "high", r.ExecutionStep, 0.9
		}
	}
	return directRule(r)
}

func directRule(r Request) (string, string, float64) {
	if r.ComplexContent {
		return "high", "content_requires_high_capability", 1
	}
	if r.ToolFailureCount() > 0 {
		return "high", "tool_error_signal", 0.8
	}
	text := strings.ToLower(r.Text)
	// A bounded identifier lookup may mention the architecture it searches.
	// It is not a design request. Do not apply this exception to background
	// prompts (which may include security/permission checks) or compaction.
	if r.RequestClass == "" || r.RequestClass == "main" || r.RequestClass == "subagent" {
		if scopedArchitectureEdit(text) {
			// Keep the original task intact for the model classifier.
			return "", "uncertain", 0
		}
		if isLookupTask(text) {
			return "low", "lookup_task_rule", 0.8
		}
	}
	if complexWords.MatchString(text) || containsCJKTerm(text, complexCJK) || explicitAnalysis.MatchString(text) {
		return "high", "complexity_rule", 0.85
	}
	if r.RequestClass == "main" && summaryWithJudgment(text) {
		return "high", "summary_requires_judgment", 0.9
	}
	if len(text) > 0 && utf8.RuneCountInString(text) < 1800 && (simpleWords.MatchString(text) || containsCJKTerm(text, simpleCJK)) {
		return "low", "simple_task_rule", 0.8
	}
	return "", "uncertain", 0
}

// English keywords match whole words, so "format" does not fire inside
// "information". Chinese has no word boundaries: a keyword is rejected only
// inside known compounds, such as 并发送 (and send) or 框架构建 (build a framework).
var complexWords = regexp.MustCompile(`\b(architectur\w*|deadlock\w*|race conditions?|security|migrations?|distributed)\b`)
var explicitAnalysis = regexp.MustCompile(`根因分析|(并|再|同时)(分析|排查|诊断)|分析.{0,32}(原因|为何|瓶颈|影响|延迟)|排查.{0,32}(原因|瓶颈|超时)|\b(diagnose|analyze|analyse)\b.{0,40}\b(cause|latency|bottleneck|impact)\b`)
var simpleWords = regexp.MustCompile(`\b(explain\w*|summari[sz]e\w*|translate\w*|rename\w*|typos?|format\w*)\b`)

type cjkTerm struct{ term, notBefore, notAfter string }

var complexCJK = []cjkTerm{{"跨模块", "", ""}, {"架构", "框", ""}, {"死锁", "", ""}, {"并发", "", ""},
	{"安全漏洞", "", ""}, {"分布式", "", ""}, {"重构", "", ""}, {"又错", "", ""}, {"仍然失败", "", ""}}
var simpleCJK = []cjkTerm{{"解释", "", "器"}, {"总结", "", ""}, {"翻译", "", ""}, {"重命名", "", ""}, {"拼写", "", ""}, {"格式", "", ""}, {"注释", "", ""}}

func containsCJKTerm(text string, terms []cjkTerm) bool {
	for _, t := range terms {
		for rest, offset := text, 0; ; {
			i := strings.Index(rest, t.term)
			if i < 0 {
				break
			}
			start, end := offset+i, offset+i+len(t.term)
			// In 高并发/并发表现, 并发 is the subject. In 并发送/并发现 it joins verbs.
			if t.term == "并发" && !strings.HasSuffix(text[:start], "高") && hasVerbAfterConjunction(text[start:]) {
				rest, offset = text[end:], end
				continue
			}
			before, _ := utf8.DecodeLastRuneInString(text[:start])
			after, _ := utf8.DecodeRuneInString(text[end:])
			if !strings.ContainsRune(t.notBefore, before) && !strings.ContainsRune(t.notAfter, after) {
				return true
			}
			rest, offset = text[end:], end
		}
	}
	return false
}
func hasVerbAfterConjunction(text string) bool {
	for _, phrase := range []string{"并发送", "并发布", "并发起", "并发出", "并发给", "并发表意见", "并发表文章", "并发表声明", "并发表评论", "并发现"} {
		if strings.HasPrefix(text, phrase) {
			return true
		}
	}
	return false
}

func Estimate(r Request, p Provider, cached, output int) *float64 {
	if p.Prices == nil {
		return nil
	}
	if r.MaxTokens > 0 && output > r.MaxTokens {
		output = r.MaxTokens
	}
	writeRate := p.Prices.Input
	if p.Cache.Kind == "explicit" && r.CacheEnabled {
		writeRate = p.Prices.CacheWrite5m
		if r.Cache1h {
			writeRate = p.Prices.CacheWrite1h
		}
	}
	cacheable := r.Tokens
	if p.Cache.Kind == "explicit" && len(r.CacheBreakpoints) > 0 {
		cacheable = r.CacheableTokens
	}
	cached = max(0, min(cached, cacheable))
	write := max(0, cacheable-cached)
	ordinary := max(0, r.Tokens-cacheable)
	cost := (float64(write)*writeRate + float64(ordinary)*p.Prices.Input + float64(cached)*p.Prices.CacheRead + float64(output)*p.Prices.Output) / 1e6
	return &cost
}
func Decide(c Config, r Request, b *branch, recommend, reason string, confidence float64) Decision {
	return decideWithParent(c, r, b, recommend, reason, confidence, nil)
}

func decideWithParent(c Config, r Request, b *branch, recommend, reason string, confidence float64, parent *Decision) Decision {
	d := Decision{RoutingVersion: RoutingVersion, Recommended: recommend, Confidence: confidence, Reasons: []string{reason}, Classifier: "rules", TaskChars: utf8.RuneCountInString(r.Text), TaskExtraction: r.TaskExtraction, ProtectionReasons: r.ProtectionReasons, CachePredictionVersion: "block-prefix-v4"}
	_, d.SwitchBlockedReason = historyConstraint(c, r, b)
	d.SwitchAllowed = d.SwitchBlockedReason == ""
	if override := historyOverrideReason(c, r); override != "" {
		d.Reasons = append(d.Reasons, override)
	}
	if d.Recommended == "" {
		d.Recommended = "high"
		d.Reasons = append(d.Reasons, "uncertain_use_high")
	}
	now := time.Now()
	if parent != nil {
		// The high-tier alternative retains the full prompt and its cache.
		d.HighCached, d.HighCache = parent.HighCached, parent.HighCache
		d.HighNativeCost, d.HighCurrency = parent.HighNativeCost, parent.HighCurrency
	} else {
		high := c.High
		high.Prices, _ = high.Prices.At(now)
		d.HighCached, d.HighCache = predictCache(r, high, b.Cache["high"], b.Shapes["high"], now)
		d.HighNativeCost = Estimate(r, high, d.HighCached, c.Policy.EstimatedOutputTokens)
		if high.Prices != nil {
			d.HighCurrency = high.Prices.Currency
		}
	}
	d.LowCached, d.LowCache = predictCache(r, c.Low, b.Cache["low"], b.Shapes["low"], now)
	low := c.Low
	low.Prices, _ = c.Low.Prices.At(now)
	d.LowNativeCost = Estimate(r, low, d.LowCached, c.Policy.EstimatedOutputTokens)
	if low.Prices != nil {
		d.LowCurrency = low.Prices.Currency
	}
	if d.HighCurrency == "USD" {
		d.HighCost = d.HighNativeCost
	}
	if d.LowCurrency == "USD" {
		d.LowCost = d.LowNativeCost
	}
	d.CostComparable = d.HighNativeCost != nil && d.LowNativeCost != nil && d.HighCurrency == d.LowCurrency
	if d.CostComparable {
		d.ComparisonHigh, d.ComparisonLow, d.ComparisonCurrency = d.HighNativeCost, d.LowNativeCost, d.HighCurrency
	} else if c.Policy.ExchangeRate != nil && c.Policy.ExchangeRate.Validate() == nil {
		d.ComparisonHigh = c.Policy.ExchangeRate.usd(d.HighNativeCost, d.HighCurrency)
		d.ComparisonLow = c.Policy.ExchangeRate.usd(d.LowNativeCost, d.LowCurrency)
		if d.ComparisonHigh != nil && d.ComparisonLow != nil {
			d.CostComparable = true
			d.ComparisonCurrency = "USD"
			snapshot := *c.Policy.ExchangeRate
			d.ExchangeRate = &snapshot
			d.Reasons = append(d.Reasons, "configured_exchange_rate")
		}
	}
	output := r.MaxTokens
	if output == 0 {
		output = c.Policy.EstimatedOutputTokens
	}
	d.ContextBudget = &ContextBudget{EstimatedInput: r.Tokens, ReservedOutput: output, EstimatedTotal: r.Tokens + output, HighLimit: c.High.ContextTokens, LowLimit: c.Low.ContextTokens, EstimateMethod: "request_bytes_div_2_excluding_known_metadata_and_media"}
	eligibleHigh := r.Tokens+output <= c.High.ContextTokens
	eligibleLow := r.Tokens+output <= c.Low.ContextTokens && !r.ComplexContent
	// High's compatibility with these features still needs a real-provider preflight.
	if r.Protected {
		eligibleLow = false
	}
	d.Proposed = d.Recommended
	if d.Recommended == "low" {
		if d.LowNativeCost == nil || d.HighNativeCost == nil {
			d.Reasons = append(d.Reasons, "prices_unknown_use_recommendation")
		} else if !d.CostComparable {
			d.Reasons = append(d.Reasons, "currency_not_comparable")
		} else if *d.ComparisonHigh <= *d.ComparisonLow {
			d.Proposed = "high"
			d.Reasons = append(d.Reasons, "high_estimated_cheaper")
		}
	}
	if d.Proposed == "low" && !eligibleLow {
		d.Proposed = "high"
		d.Reasons = append(d.Reasons, lowRestriction(c, r))
	}
	if b.Current == "high" && d.Proposed == "low" && d.CostComparable && *d.ComparisonHigh > 0 {
		if (*d.ComparisonHigh-*d.ComparisonLow) / *d.ComparisonHigh < c.Policy.MinSwitchSaving {
			d.Proposed = "high"
			d.Reasons = append(d.Reasons, "switch_saving_below_threshold")
		}
	}
	// For supported history from low, protection means keep low rather than upgrade.
	if d.SwitchBlockedReason != "" {
		d.Reasons = append(d.Reasons, d.SwitchBlockedReason)
		if b.Current == "" {
			if c.Mode == "auto" {
				d.Error = "unknown_history_origin"
				d.Reasons = append(d.Reasons, "resume_with_fixed_model_to_establish_origin")
			}
		} else if d.Proposed != b.Current {
			d.Proposed = b.Current
			d.Reasons = append(d.Reasons, "history_compatibility_lock")
		}
	}
	d.Selected = d.Proposed
	switch c.Mode {
	case "shadow":
		d.Selected = "high"
		d.Reasons = append(d.Reasons, "shadow_executes_high")
	case "high", "low":
		d.Selected = c.Mode
		d.Reasons = append(d.Reasons, "fixed_mode")
	}
	// Fixed mode is the user's explicit assertion of history compatibility.
	if c.Mode == "low" {
		eligibleLow = r.Tokens+output <= c.Low.ContextTokens
	}
	if d.Selected == "low" && b.Current == "low" && r.Protected && c.Mode != "low" {
		// Same-source history permits continuing its protected blocks, but does
		// not grant support for images, documents or other high-only content.
		eligibleLow = r.Tokens+output <= c.Low.ContextTokens && !r.ComplexContent
	}
	if d.Error == "" && ((d.Selected == "high" && !eligibleHigh) || (d.Selected == "low" && !eligibleLow)) {
		switch {
		case output >= d.ContextBudget.limit(d.Selected):
			d.Error = "output_budget_exceeds_context"
		case r.Tokens+output > d.ContextBudget.limit(d.Selected):
			d.Error = "selected_model_context_limit"
		default:
			d.Error = "selected_model_content_unsupported"
		}
	}
	return d
}

// Local complexity and content capability rules may upgrade despite thinking history.
// This is a routing policy override, not a claim that foreign signatures are
// compatible. Forwarding still preserves every block; upstream errors surface.
// Server-side state and unknown protection types retain their history lock.
// Plain text history locked by allow_text_switch=false is less constrained than
// thinking history, so the same upgrades apply to it.
func historyOverrideReason(c Config, r Request) string {
	if c.Mode != "auto" || !r.HasHistory {
		return ""
	}
	suffix := "_overrides_thinking"
	if !r.Protected {
		if c.Policy.AllowTextSwitch {
			return "" // nothing is locked
		}
		suffix = "_overrides_text_lock"
	} else if len(r.ProtectionReasons) == 0 {
		return ""
	}
	for _, kind := range r.ProtectionReasons {
		if kind != "thinking" && kind != "redacted_thinking" {
			return ""
		}
	}
	tier, reason, _ := Rule(r)
	// History protection outlives the temporary high-tier recommendation.
	// Only this round's verified return can invoke ordinary coordination.
	matchedReturn := r.LocalWorkerReturned || r.ExecutorReturned
	if reason == "reviewer_handback_coordination" && matchedReturn {
		reason = "cooperation_coordination"
	}
	if tier == "high" && (r.ProtectHandbackHistory || r.ReviewerHandback != "") && !matchedReturn {
		// Only independent evidence on this turn can override the lock. Text
		// retained from before a hand-back is not a fresh complexity signal.
		r.Text = ""
		if isNewQuestionText(r.CurrentUserText) {
			r.Text = r.CurrentUserText
		}
		tier, reason, _ = directRule(r)
	}
	if r.KeepLowReviewHistory && reason == "cooperation_coordination" {
		tier, reason, _ = directRule(r)
	}
	if tier == "high" {
		switch reason {
		case "complexity_rule":
			return "complexity" + suffix
		case "content_requires_high_capability":
			return "capability" + suffix
		case "cooperation_coordination":
			return "cooperation_coordination" + suffix
		}
	}
	return ""
}

// A new prompt ID alone does not clear protected history. In auto mode only
// explicit complexity/capability rules can override a thinking-only history lock.
func historyConstraint(c Config, r Request, b *branch) (string, string) {
	if !r.HasHistory {
		return "", ""
	}
	if historyOverrideReason(c, r) != "" {
		return "", ""
	}
	if !r.Protected && c.Policy.AllowTextSwitch {
		return "", ""
	}
	if b.Current == "" {
		return "", "unknown_history_origin"
	}
	if r.Protected {
		return b.Current, "protected_history_requires_same_model"
	}
	return b.Current, "text_history_switch_disabled"
}

func lowRestriction(c Config, r Request) string {
	if r.Protected {
		return "low_protected_content"
	}
	if r.ComplexContent {
		return "low_unsupported_content"
	}
	output := r.MaxTokens
	if output == 0 {
		output = c.Policy.EstimatedOutputTokens
	}
	if r.Tokens+output > c.Low.ContextTokens {
		return "low_context_limit"
	}
	return ""
}

func classifierSkip(c Config, r Request, b *branch, tier string) string {
	if c.Mode == "high" || c.Mode == "low" {
		return "fixed_mode"
	}
	if historyOverrideReason(c, r) != "" {
		return "rule_decided"
	}
	if _, reason := historyConstraint(c, r, b); reason != "" {
		return reason
	}
	if reason := lowRestriction(c, r); reason != "" {
		return reason
	}
	output := r.MaxTokens
	if output == 0 {
		output = c.Policy.EstimatedOutputTokens
	}
	if r.Tokens+output > c.High.ContextTokens {
		return "high_context_limit"
	}
	if tier != "" {
		return "rule_decided"
	}
	if !c.Classifier.Enabled {
		return "classifier_disabled"
	}
	return ""
}
