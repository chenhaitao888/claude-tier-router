package router

import "strings"

// A periodic worker request has its own cache and budget. Only carry the
// source tier of its signed history, never the worker role or its permissions.
func (g *Gateway) auxiliaryOrigin(req Request, rec Record, b *branch) string {
	if g.Config.Mode != "auto" || b.Current != "" || rec.Class != "auxiliary" || rec.Agent == "" || rec.Prompt == "" ||
		rec.RunID == "" || rec.Session == "" || strings.HasPrefix(rec.Session, "unattributed-") ||
		!req.HasHistory || !req.Protected || len(req.ProtectionReasons) == 0 || req.ComplexContent {
		return ""
	}
	if _, reason := historyConstraint(g.Config, req, b); reason != "unknown_history_origin" {
		return ""
	}
	for _, kind := range req.ProtectionReasons {
		if kind != "thinking" && kind != "redacted_thinking" {
			return ""
		}
	}
	return g.liveWorkerTier(rec)
}

func (g *Gateway) liveWorkerTier(rec Record) string {
	// Require a successful dispatch from this gateway, same attempt,
	// exact session, prompt, agent, role and configured model. Reject mixed
	// origins rather than deriving ownership from the requested alias.
	var tier, model, role string
	err := g.Store.db.QueryRow(`SELECT MIN(json_extract(r.payload,'$.actual_tier')),
		MIN(json_extract(r.payload,'$.model')), MIN(json_extract(c.payload,'$.role'))
		FROM records r JOIN cooperation_runs c ON c.session=r.session AND c.prompt=r.prompt
			AND c.agent=json_extract(r.payload,'$.agent_id')
		WHERE r.session=? AND r.prompt=? AND c.agent=? AND r.kind='inference'
			AND json_extract(r.payload,'$.request_class')='subagent'
			AND json_extract(r.payload,'$.run_id')=? AND json_extract(r.payload,'$.http_status')=200
			AND json_extract(r.payload,'$.complete')=1 AND json_extract(c.payload,'$.status')='running'
			AND json_extract(r.payload,'$.cooperation.worker_attempt')=json_extract(c.payload,'$.attempts')
		HAVING COUNT(DISTINCT json_extract(r.payload,'$.actual_tier'))=1
			AND COUNT(DISTINCT json_extract(r.payload,'$.model'))=1
			AND MIN(COALESCE(json_extract(r.payload,'$.cooperation.role')=json_extract(c.payload,'$.role'),0))=1`,
		rec.Session, rec.Prompt, rec.Agent, rec.RunID).Scan(&tier, &model, &role)
	if err != nil || (role != "executor" || tier != "low") && (role != "reviewer" || tier != "high") ||
		g.Config.Provider(tier).Model != model {
		return ""
	}
	return tier
}

func (g *Gateway) workerAuxiliaryDecision(req Request, origin string) Decision {
	// This is a signed continuation of the known worker, not a new task.
	// Keep the independent auxiliary branch cold and validate its own budget.
	d := Decide(g.Config, req, &branch{Current: origin}, origin, "auxiliary_worker_history", 1)
	d.Reasons = []string{"auxiliary_worker_history"}
	d.ClassifierSkipReason = "auxiliary_worker_history"
	return d
}
