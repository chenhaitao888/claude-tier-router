package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	_ "modernc.org/sqlite"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Record struct {
	Cooperation          *CooperationTrace     `json:"cooperation,omitempty"`
	ID                   string                `json:"id"`
	RunID                string                `json:"run_id,omitempty"`
	ParentID             string                `json:"parent_id,omitempty"`
	Kind                 string                `json:"kind"`
	Session              string                `json:"session_id"`
	Prompt               string                `json:"prompt_id"`
	Agent                string                `json:"agent_id"`
	AuxiliaryKind        string                `json:"auxiliary_kind,omitempty"`
	AuxiliaryOrigin      string                `json:"auxiliary_origin,omitempty"`
	HistoryProviderID    string                `json:"history_provider_id,omitempty"`
	RestoredTier         string                `json:"restored_history_tier,omitempty"`
	OriginRequestID      string                `json:"history_origin_request_id,omitempty"`
	HandbackAgents       []string              `json:"handback_agent_ids,omitempty"`
	ReviewerHandback     string                `json:"reviewer_handback_agent_id,omitempty"`
	Class                string                `json:"request_class"`
	Started              time.Time             `json:"started_at"`
	Mode                 string                `json:"mode"`
	Policy               string                `json:"policy_version"`
	Decision             Decision              `json:"decision"`
	ClassifierDiagnostic *ClassifierDiagnostic `json:"classifier_diagnostic,omitempty"`
	Actual               string                `json:"actual_tier"`
	Model                string                `json:"model"`
	Prices               *Prices               `json:"price_snapshot"`
	HTTPStatus           int                   `json:"http_status"`
	Complete             bool                  `json:"complete"`
	StopReason           string                `json:"stop_reason,omitempty"`
	CacheObservation     string                `json:"cache_observation,omitempty"`
	Error                string                `json:"error,omitempty"`
	DurationMS           int64                 `json:"duration_ms"`
	FirstByteMS          int64                 `json:"first_byte_ms"`
	Usage                Usage                 `json:"usage"`
	CostUSD              *float64              `json:"cost_usd"`
	CostAmount           *float64              `json:"cost_amount"`
	CostCurrency         string                `json:"cost_currency"`
	PricedAt             time.Time             `json:"priced_at,omitempty"`
	PricePeriod          string                `json:"price_period,omitempty"`
	Retrospective        *RetrospectiveCost    `json:"retrospective_estimate,omitempty"`
	CostStatus           string                `json:"cost_status"`
}
type Feedback struct {
	Session       string         `json:"session_id"`
	Prompt        string         `json:"prompt_id"`
	Outcome       string         `json:"outcome"`
	FirstAttempt  string         `json:"first_attempt,omitempty"`
	Note          string         `json:"note"`
	Source        string         `json:"source"`
	Updated       time.Time      `json:"updated_at"`
	Rubric        string         `json:"rubric,omitempty"`
	RubricVersion string         `json:"rubric_version,omitempty"`
	Checks        []QualityCheck `json:"checks,omitempty"`
}

// db is the single writer used by the request path. Dashboard aggregation reads
// the whole ledger, so it uses read, a separate query-only pool: WAL readers
// never block the writer, and a refresh cannot delay request bookkeeping.
type Store struct{ db, read *sql.DB }

// The configuration names a filesystem path. SQLite interprets '?' as the
// start of DSN options. Reject it before creating or chmodding either file.
func validateDatabasePath(path string) error {
	if strings.Contains(path, "?") {
		return errors.New("database path must not contain '?'")
	}
	return nil
}

func OpenStore(path string) (*Store, error) {
	if err := validateDatabasePath(path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	// SQLite gives the -wal and -shm files the database file's mode, so the
	// database must be private before the first connection creates them.
	if f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0600); err != nil {
		return nil, err
	} else if err = f.Close(); err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;
 CREATE TABLE IF NOT EXISTS records(id TEXT PRIMARY KEY, started TEXT NOT NULL, session TEXT NOT NULL, prompt TEXT NOT NULL, kind TEXT NOT NULL, payload TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS records_started ON records(started);
 CREATE TABLE IF NOT EXISTS feedback(session TEXT NOT NULL, prompt TEXT NOT NULL, payload TEXT NOT NULL, PRIMARY KEY(session,prompt));
 CREATE TABLE IF NOT EXISTS task_labels(session TEXT NOT NULL, prompt TEXT NOT NULL, payload TEXT NOT NULL, PRIMARY KEY(session,prompt));
 CREATE TABLE IF NOT EXISTS cooperation_runs(session TEXT NOT NULL, prompt TEXT NOT NULL, agent TEXT NOT NULL, payload TEXT NOT NULL, PRIMARY KEY(session,prompt,agent));
 CREATE INDEX IF NOT EXISTS records_task ON records(session,prompt);
 CREATE INDEX IF NOT EXISTS records_reviewer_frame ON records(session,json_extract(payload,'$.reviewer_handback_agent_id'),prompt)
   WHERE kind='inference' AND json_extract(payload,'$.reviewer_handback_agent_id') IS NOT NULL;
 CREATE INDEX IF NOT EXISTS records_worker_dispatch ON records(session,json_extract(payload,'$.agent_id'),prompt)
   WHERE kind='inference' AND json_extract(payload,'$.cooperation.role') IN ('executor','reviewer')
   AND json_extract(payload,'$.actual_tier') IN ('high','low');
 CREATE INDEX IF NOT EXISTS cooperation_runs_agent ON cooperation_runs(session,agent);
 CREATE TABLE IF NOT EXISTS cooperation_batches(session TEXT NOT NULL, prompt TEXT NOT NULL, tool TEXT NOT NULL, first_digest TEXT NOT NULL,
   signal_request TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'probe', continued INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(session,prompt,tool));
 CREATE TABLE IF NOT EXISTS cooperation_low_batches(session TEXT NOT NULL, prompt TEXT NOT NULL, tool TEXT NOT NULL, first_digest TEXT NOT NULL,
   signal_request TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'probe', continued INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(session,prompt,tool));
 CREATE TABLE IF NOT EXISTS cooperation_batch_calls(session TEXT NOT NULL, call TEXT NOT NULL, tool TEXT NOT NULL, request TEXT NOT NULL,
   outcome TEXT NOT NULL DEFAULT '', PRIMARY KEY(session,call,tool));
 CREATE INDEX IF NOT EXISTS batch_executor_failures ON cooperation_batch_calls(request) WHERE outcome='executor_failed';
 CREATE TABLE IF NOT EXISTS task_continuations(session TEXT NOT NULL, prompt TEXT NOT NULL, root TEXT NOT NULL, PRIMARY KEY(session,prompt));
 CREATE INDEX IF NOT EXISTS task_continuations_root ON task_continuations(session,root);
 CREATE TABLE IF NOT EXISTS reviewer_handbacks(session TEXT NOT NULL, prompt TEXT NOT NULL, agent TEXT NOT NULL,
   owner_prompt TEXT NOT NULL, PRIMARY KEY(session,prompt));
 CREATE INDEX IF NOT EXISTS reviewer_handbacks_pending ON reviewer_handbacks(session,agent) WHERE owner_prompt='';
 CREATE VIEW IF NOT EXISTS task_record_roots AS SELECT r.*,COALESCE(a.root,r.prompt) AS root_prompt
   FROM records r LEFT JOIN task_continuations a ON a.session=r.session AND a.prompt=r.prompt;
 CREATE TABLE IF NOT EXISTS jev_samples(request_id TEXT PRIMARY KEY, run_id TEXT NOT NULL, source TEXT NOT NULL, baseline TEXT NOT NULL,
   result TEXT NOT NULL, expected TEXT NOT NULL DEFAULT '');
 CREATE INDEX IF NOT EXISTS jev_samples_run ON jev_samples(run_id);
 CREATE TABLE IF NOT EXISTS question_reviews(session TEXT NOT NULL, prompt TEXT NOT NULL,
   tier TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT 'pending', confidence REAL NOT NULL DEFAULT 0,
   hinted INTEGER NOT NULL DEFAULT 0, stop_nudge INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(session,prompt));
 CREATE TABLE IF NOT EXISTS execution_calls(session TEXT NOT NULL, agent TEXT NOT NULL, call TEXT NOT NULL, tool TEXT NOT NULL, request TEXT NOT NULL, signal TEXT NOT NULL DEFAULT '',
   PRIMARY KEY(session,agent,call,tool));
 CREATE INDEX IF NOT EXISTS execution_calls_request ON execution_calls(request);
 CREATE INDEX IF NOT EXISTS records_exhausted_executors ON records(session,prompt)
   WHERE json_extract(payload,'$.error')='cooperation_executor_budget';
 CREATE TABLE IF NOT EXISTS execution_signals(session TEXT NOT NULL, prompt TEXT NOT NULL, stage TEXT NOT NULL, request TEXT NOT NULL, call TEXT NOT NULL, action TEXT NOT NULL,
   PRIMARY KEY(session,prompt,stage));
 CREATE TABLE IF NOT EXISTS async_launches(session TEXT NOT NULL, call TEXT NOT NULL, agent TEXT NOT NULL, role TEXT NOT NULL,
    plan TEXT NOT NULL, prompt TEXT NOT NULL, PRIMARY KEY(session,call));
 CREATE INDEX IF NOT EXISTS async_launches_agent ON async_launches(session,agent);
 CREATE INDEX IF NOT EXISTS records_peer_frames ON records(session,prompt)
   WHERE kind='inference' AND json_extract(payload,'$.handback_agent_ids') IS NOT NULL;
 PRAGMA user_version=10;`)
	if err != nil {
		db.Close()
		return nil, err
	}
	// Side files left by an older version may predate the private database.
	for _, side := range []string{path + "-wal", path + "-shm"} {
		if err = os.Chmod(side, 0600); err != nil && !errors.Is(err, os.ErrNotExist) {
			db.Close()
			return nil, err
		}
	}
	read, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=query_only(1)")
	if err == nil {
		read.SetMaxOpenConns(4)
		err = read.Ping()
	}
	if err != nil {
		if read != nil {
			read.Close()
		}
		db.Close()
		return nil, err
	}
	return &Store{db, read}, nil
}
func (s *Store) Close() error { return errors.Join(s.read.Close(), s.db.Close()) }
func (s *Store) Save(r Record) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := saveRecord(ctx, s.db, r); err != nil {
		return err
	}
	if r.Kind == "inference" && r.Agent != "" && r.Cooperation != nil && r.Actual != "" && r.HTTPStatus != 0 &&
		(r.Cooperation.Role == "reviewer" || r.Cooperation.Role == "executor") {
		s.retryReviewerHandback(r.Session, r.Agent)
	}
	return nil
}

func saveRecord(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "INSERT INTO records VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET payload=excluded.payload", r.ID, r.Started.UTC().Format(time.RFC3339Nano), r.Session, r.Prompt, r.Kind, string(b))
	return err
}
func (s *Store) Records(limit int) ([]Record, error) {
	if limit < 1 || limit > 1000 {
		limit = 200
	}
	rows, err := s.read.Query("SELECT payload FROM records ORDER BY started DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Record{}
	for rows.Next() {
		var b string
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		var r Record
		if err = json.Unmarshal([]byte(b), &r); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}
func (s *Store) Feedback(f Feedback) error {
	if f.Session == "" || f.Prompt == "" || len(f.Note) > 2000 {
		return errors.New("session_id, prompt_id required; note max 2000 bytes")
	}
	if err := f.validateQuality(); err != nil {
		return err
	}
	root, err := s.existingTaskPrompt(f.Session, f.Prompt)
	if err != nil {
		return err
	}
	f.Prompt = root
	f.Source = "manual"
	f.Updated = time.Now().UTC()
	b, _ := json.Marshal(f)
	_, err = s.db.Exec(`INSERT INTO feedback VALUES(?,?,?) ON CONFLICT(session,prompt) DO UPDATE SET payload=
		CASE WHEN json_type(excluded.payload,'$.first_attempt') IS NULL
			THEN json_patch(excluded.payload,json_object('first_attempt',json_extract(feedback.payload,'$.first_attempt')))
			ELSE excluded.payload END`, f.Session, f.Prompt, string(b))
	return err
}
func (s *Store) Feedbacks() ([]Feedback, error) {
	views, err := s.FeedbackViews()
	if err != nil {
		return nil, err
	}
	out := make([]Feedback, 0, len(views))
	for _, view := range views {
		out = append(out, view.Feedback)
	}
	return out, nil
}
