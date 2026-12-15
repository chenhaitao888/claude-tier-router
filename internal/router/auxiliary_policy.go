package router

import (
	"context"
	"crypto/sha256"
	"strings"
	"time"
)

// Shapes are diagnostic clues, never proof of purpose or authorization.
func auxiliaryKind(rec Record, maxTokens int) string {
	switch {
	case rec.Agent == "" && rec.Prompt == "" && maxTokens == 2112:
		return "permission_candidate"
	case rec.Agent != "" && rec.Prompt != "" && maxTokens == 2108:
		return "worker_periodic_candidate"
	default:
		return "other"
	}
}

// Only replace an otherwise necessary classification. Rules, history and
// capability checks retain precedence; Decide still checks price and limits.
func (g *Gateway) periodicWorkerTier(req Request, r Record) string {
	if !g.Config.Cooperation.WorkerAuxiliaryRouting || !g.Config.Policy.AllowTextSwitch || g.Config.Mode != "auto" ||
		r.Class != "auxiliary" || r.AuxiliaryKind != "worker_periodic_candidate" || req.MaxTokens != 2108 ||
		r.RunID == "" || r.Session == "" || strings.HasPrefix(r.Session, "unattributed-") ||
		req.Protected || req.ComplexContent || req.CurrentNonText || req.HasHistory || req.ToolFailureCount() != 0 ||
		req.Fields["tools"] != nil || req.Fields["tool_choice"] != nil || req.Fields["mcp_servers"] != nil || req.Fields["container"] != nil {
		return ""
	}
	return g.liveWorkerTier(r)
}

// Engine.Acquire serializes this branch (session, worker, class and prompt).
// Reuse only the tier recommendation for an identical request. Never cache
// model outputs, permission decisions, failed votes or truncated-prefix keys.
type auxiliaryVote struct {
	digest       [32]byte
	tier, reason string
	confidence   float64
	until        time.Time
}

func (g *Gateway) auxiliaryClassification(ctx context.Context, rec Record, req Request, b *branch) (string, string, float64, bool) {
	key := sha256.Sum256(req.Raw)
	if prev := b.auxiliaryVote; prev.digest == key && time.Now().Before(prev.until) {
		return prev.tier, prev.reason, prev.confidence, false
	}
	tier, reason, confidence := g.classify(ctx, rec, req)
	if reason == "classifier_simple" || reason == "classifier_complex" {
		b.auxiliaryVote = auxiliaryVote{key, tier, reason, confidence, time.Now().Add(time.Minute)}
	}
	return tier, reason, confidence, true
}
