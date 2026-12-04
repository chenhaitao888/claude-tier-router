package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
)

type jevSampleView struct {
	RequestID string    `json:"request_id"`
	Session   string    `json:"session_id"`
	Prompt    string    `json:"prompt_id"`
	Root      string    `json:"root_prompt_id"`
	Started   string    `json:"started_at"`
	Class     string    `json:"request_class"`
	Label     string    `json:"task_title,omitempty"`
	Actual    string    `json:"actual_tier"`
	Source    string    `json:"source"`
	Baseline  string    `json:"baseline"`
	Expected  string    `json:"expected"`
	Result    JevResult `json:"result"`
}

type tierErrors struct {
	FalseLow  int `json:"false_low"`
	FalseHigh int `json:"false_high"`
	Abstained int `json:"abstained"`
}

func (e *tierErrors) add(expected, choice string, n int) {
	switch {
	case choice == "uncertain":
		e.Abstained += n
	case expected == "high" && choice == "low":
		e.FalseLow += n
	case expected == "low" && choice == "high":
		e.FalseHigh += n
	}
}

type comparisonCounts struct {
	Samples       int        `json:"samples"`
	Valid         int        `json:"valid"`
	Disagreements int        `json:"disagreements"`
	Labeled       int        `json:"labeled"`
	ExpectedHigh  int        `json:"expected_high"`
	ExpectedLow   int        `json:"expected_low"`
	Baseline      tierErrors `json:"baseline"`
	Jev           tierErrors `json:"jev"`
	KnownCostUSD  float64    `json:"known_cost_usd"`
	Priced        int        `json:"priced"`
}

type comparisonPage struct {
	BusyThisRun uint64 `json:"busy_this_run"`
	Pagination
	Samples []jevSampleView              `json:"samples"`
	Counts  map[string]*comparisonCounts `json:"counts"`
}

func (s *Store) comparisonPage(ctx context.Context, p Pagination, run, filter string) (comparisonPage, error) {
	out := comparisonPage{Samples: []jevSampleView{}, Counts: map[string]*comparisonCounts{"flash": {}, "rule": {}}}
	tx, err := s.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	where := " WHERE 1=1"
	args := []any{}
	if run != "" {
		where += " AND j.run_id=?"
		args = append(args, run)
	}
	choice := "json_extract(j.result,'$.choice')"
	status := "json_extract(j.result,'$.status')"
	cost := "json_extract(j.result,'$.cost_usd')"
	rows, err := tx.QueryContext(ctx, "SELECT source,baseline,expected,COALESCE("+choice+",''),"+status+",count(*),count("+cost+"),coalesce(sum("+cost+"),0) FROM jev_samples j"+where+" GROUP BY 1,2,3,4,5", args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var source, base, expected, answer, state string
		var n, priced int
		var amount float64
		if err := rows.Scan(&source, &base, &expected, &answer, &state, &n, &priced, &amount); err != nil {
			return out, err
		}
		c := out.Counts[source]
		if c == nil {
			continue
		}
		c.Samples += n
		c.Priced += priced
		c.KnownCostUSD += amount
		if expected != "" {
			c.Labeled += n
		}
		if state != "ok" {
			continue
		}
		c.Valid += n
		if base == "unavailable" {
			continue
		}
		if base != answer {
			c.Disagreements += n
		}
		switch expected {
		case "high":
			c.ExpectedHigh += n
		case "low":
			c.ExpectedLow += n
		default:
			continue
		}
		c.Baseline.add(expected, base, n)
		c.Jev.add(expected, answer, n)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	if err = rows.Close(); err != nil {
		return out, err
	}
	switch filter {
	case "disagreement":
		where += " AND " + status + "='ok' AND j.baseline<>'unavailable' AND j.baseline<>" + choice
	case "unlabeled":
		where += " AND j.expected=''"
	}
	var total int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM jev_samples j"+where, args...).Scan(&total); err != nil {
		return out, err
	}
	p.setTotal(total)
	out.Pagination = p
	args = append(args, p.PageSize, (p.Page-1)*p.PageSize)
	rows, err = tx.QueryContext(ctx, `SELECT j.request_id,r.session,r.prompt,r.root_prompt,r.started,
	coalesce(json_extract(r.payload,'$.request_class'),''),coalesce(json_extract(l.payload,'$.title'),''),
	coalesce(json_extract(r.payload,'$.actual_tier'),''),j.source,j.baseline,j.expected,j.result
	FROM jev_samples j JOIN task_record_roots r ON r.id=j.request_id
	LEFT JOIN task_labels l ON l.session=r.session AND l.prompt=r.root_prompt`+where+" ORDER BY r.started DESC,r.id DESC LIMIT ? OFFSET ?", args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var v jevSampleView
		var raw string
		if err = rows.Scan(&v.RequestID, &v.Session, &v.Prompt, &v.Root, &v.Started, &v.Class, &v.Label, &v.Actual, &v.Source, &v.Baseline, &v.Expected, &raw); err != nil {
			return out, err
		}
		if err = json.Unmarshal([]byte(raw), &v.Result); err != nil {
			return out, err
		}
		out.Samples = append(out.Samples, v)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	if err = rows.Close(); err != nil {
		return out, err
	}
	return out, tx.Commit()
}

func (g *Gateway) jevComparisons(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, err := parsePagination(q)
	filter, scope := q.Get("filter"), q.Get("scope")
	if err != nil || (filter != "" && filter != "all" && filter != "disagreement" && filter != "unlabeled") || (scope != "" && scope != "all" && scope != "current") {
		errorJSON(w, 400, "invalid comparison filter, scope or pagination")
		return
	}
	run := g.RunID
	if scope == "all" {
		run = ""
	}
	result, err := g.Store.comparisonPage(r.Context(), p, run, filter)
	if err != nil {
		errorJSON(w, 500, "could not read Jev comparisons")
		return
	}
	if g.jev != nil {
		result.BusyThisRun = g.jev.busy.Load()
	}
	jsonResponse(w, result)
}

func (g *Gateway) jevLabel(w http.ResponseWriter, r *http.Request) {
	var label struct {
		RequestID string  `json:"request_id"`
		Expected  *string `json:"expected"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	d.DisallowUnknownFields()
	if d.Decode(&label) != nil || d.Decode(new(any)) != io.EOF || label.RequestID == "" || label.Expected == nil {
		errorJSON(w, 400, "expected request_id and expected tier")
		return
	}
	switch *label.Expected {
	case "high", "low", "uncertain", "":
	default:
		errorJSON(w, 400, "invalid expected tier")
		return
	}
	result, err := g.Store.db.ExecContext(r.Context(), "UPDATE jev_samples SET expected=? WHERE request_id=?", *label.Expected, label.RequestID)
	if err != nil {
		errorJSON(w, 500, "could not save label")
		return
	}
	n, err := result.RowsAffected()
	if err != nil {
		errorJSON(w, 500, "could not verify saved label")
		return
	}
	if n == 0 {
		errorJSON(w, 404, "comparison sample not found")
		return
	}
	jsonResponse(w, map[string]bool{"saved": true})
}
