package router

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
)

// Provider aliases can be reused at another endpoint. Fingerprint the
// normalized route, excluding the API key, headers and all message content.
func (p Provider) historyIdentity() string {
	sum := sha256.Sum256([]byte(p.Endpoint("/v1/messages") + "\x00" + p.Model))
	return hex.EncodeToString(sum[:])
}

// Use the ledger only for this decision. Observe populates the live branch
// after a real response, so a rejected request cannot seed later requests.
func (g *Gateway) mainDecisionBranch(ctx context.Context, req Request, rec *Record, b *branch) *branch {
	if g.Config.Mode != "auto" || b.Current != "" || !req.HasHistory || rec.Agent != "" ||
		(rec.Class != "main" && rec.Class != "compaction") || rec.Session == "" ||
		strings.HasPrefix(rec.Session, "unattributed-") {
		return b
	}
	if _, reason := historyConstraint(g.Config, req, b); reason != "unknown_history_origin" {
		return b
	}
	// Local evidence cannot restore server-side tool or container state.
	for _, kind := range req.ProtectionReasons {
		if kind != "thinking" && kind != "redacted_thinking" {
			return b
		}
	}
	if req.Fields["container"] != nil || (req.Protected && len(req.ProtectionReasons) == 0) {
		return b
	}

	tier, source, err := g.Store.mainOrigin(ctx, rec.Session, g.Config)
	if err != nil {
		g.logError("could not verify prior main history")
		return b
	}
	if tier == "" {
		return b
	}
	rec.RestoredTier = tier
	rec.OriginRequestID = source
	return &branch{Current: tier}
}

// Only ordinary main responses advance the main conversation. Isolated
// text answers are also recorded as main, but they have no signed history.
// Look at the latest dispatched candidate before checking completeness:
// an interrupted 200 might already have returned a different signed block.
func (s *Store) mainOrigin(ctx context.Context, session string, cfg Config) (string, string, error) {
	const query = `WITH candidates AS (
		SELECT rowid AS ordinal,id,
			json_extract(payload,'$.actual_tier') AS tier,
			json_extract(payload,'$.model') AS model,
			COALESCE(json_extract(payload,'$.history_provider_id'),'') AS provider,
			json_extract(payload,'$.http_status') AS status,
			json_extract(payload,'$.complete') AS complete,
			COALESCE(json_extract(payload,'$.error'),'') AS failure
		FROM records
		WHERE session=? AND kind='inference'
			AND json_extract(payload,'$.request_class')='main'
			AND json_extract(payload,'$.agent_id')=''
			AND COALESCE(json_extract(payload,'$.cooperation.role'),'') IN ('','coordinator')
			AND COALESCE(json_extract(payload,'$.cooperation.text_answer'),'') IN ('','parent_fallback')
			AND COALESCE(json_extract(payload,'$.decision.task_extraction'),'')<>'visible_text_followup'
			AND COALESCE(json_extract(payload,'$.actual_tier'),'')<>''
			AND json_extract(payload,'$.http_status') IN (0,200)
	), latest AS (SELECT * FROM candidates ORDER BY ordinal DESC LIMIT 1)
	SELECT id,tier,model,provider FROM latest
	WHERE status=200 AND complete=1 AND failure='' AND tier IN ('high','low') AND model<>''
		AND NOT EXISTS (SELECT 1 FROM candidates c WHERE
			c.tier IS NOT latest.tier OR c.model IS NOT latest.model OR
			(c.provider<>'' AND c.provider<>latest.provider))`
	var id, tier, model, provider string
	err := s.read.QueryRowContext(ctx, query, session).Scan(&id, &tier, &model, &provider)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	current := cfg.Provider(tier)
	// Older ledgers have no provider fingerprint. Require one consistent
	// tier and exact model throughout the branch, including legacy rows.
	if current.Model != model || (provider != "" && provider != current.historyIdentity()) {
		return "", "", nil
	}
	return tier, id, nil
}
