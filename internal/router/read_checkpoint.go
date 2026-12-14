package router

import (
	"encoding/json"
	"strings"
)

func readTool(tool string) bool {
	return tool == "Read" || tool == "Grep" || tool == "Glob"
}

// Shell is only a hint that a source has already been inspected. Never
// block Bash, infer its permissions, replay it, or send its body to a worker.
func shellProbe(input json.RawMessage) bool {
	var m struct{ Command string }
	if json.Unmarshal(input, &m) != nil || strings.ContainsAny(m.Command, "\n\r`$<>&()\\") {
		return false
	}
	parts := strings.FieldsFunc(m.Command, func(r rune) bool { return r == '|' || r == ';' })
	if len(parts) == 0 {
		return false
	}
	for _, p := range parts {
		fields := strings.Fields(p)
		if len(fields) == 0 {
			return false
		}
		switch fields[0] {
		case "ls", "wc", "head", "tail", "cat", "grep", "pwd":
		default:
			return false
		}
	}
	return true
}

// A different source in a later model reply is a batch. Parallel calls in
// the first reply, identical retries and unrelated questions cannot claim it.
func (s *Store) readCheckpoint(e batchEvent, r Record, root, mode string) (hint string, pause, handled bool, err error) {
	if e.Tool == "Bash" && !shellProbe(e.Input) {
		return
	}
	digest := batchDigest(e.Input)
	if digest == "" {
		return
	}
	marker := "source:" + e.Tool + ":" + digest
	tx, err := s.db.Begin()
	if err != nil {
		return "", false, false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE execution_calls SET signal=? WHERE session=? AND agent='' AND call=? AND tool=? AND request=? AND signal=''`,
		marker, e.Session, e.Call, e.Tool, r.ID)
	if err != nil {
		return "", false, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", false, false, err
	}
	if n == 0 {
		var prior string
		err = tx.QueryRow("SELECT signal FROM execution_calls WHERE session=? AND agent='' AND call=? AND tool=? AND request=?", e.Session, e.Call, e.Tool, r.ID).Scan(&prior)
		if err != nil {
			return "", false, false, err
		}
		if prior == "read_pause" {
			return readInstruction(r), true, true, nil
		}
		return "", false, true, nil
	}
	eligible := r.Cooperation.LookupEligible
	if !eligible {
		err = tx.QueryRow(`SELECT COUNT(*)>0 AND MAX(c.signal=?3)=0
			FROM execution_calls c JOIN records prev ON prev.id=c.request AND prev.session=c.session
			LEFT JOIN task_continuations a ON a.session=prev.session AND a.prompt=prev.prompt
			WHERE c.session=?1 AND COALESCE(a.root,prev.prompt)=?2 AND c.agent=''
			AND c.signal LIKE 'source:%' AND json_extract(prev.payload,'$.complete')=1
			AND json_extract(prev.payload,'$.http_status')=200 AND prev.rowid < (SELECT rowid FROM records WHERE id=?4)`,
			e.Session, root, marker, r.ID).Scan(&eligible)
		if err != nil {
			return "", false, false, err
		}
	}
	if !eligible || e.Tool == "Bash" {
		return "", false, false, tx.Commit()
	}
	action := "suggest"
	if mode == "handoff" {
		action = "handoff"
	}
	_, err = tx.Exec(`INSERT INTO execution_signals(session,prompt,stage,request,call,action)
		VALUES(?,?,'read',?,?,?) ON CONFLICT DO NOTHING`, e.Session, root, r.ID, e.Call, action)
	if err != nil {
		return "", false, false, err
	}
	var owner, first, decision string
	err = tx.QueryRow("SELECT request,call,action FROM execution_signals WHERE session=? AND prompt=? AND stage='read'", e.Session, root).Scan(&owner, &first, &decision)
	if err != nil {
		return "", false, false, err
	}
	if owner == r.ID {
		if decision == "handoff" {
			_, err = tx.Exec("UPDATE execution_calls SET signal='read_pause' WHERE request=? AND tool=? AND call=?", r.ID, e.Tool, e.Call)
			if err != nil {
				return "", false, false, err
			}
			pause = true
		}
		if pause || first == e.Call {
			hint = readInstruction(r)
		}
	}
	return hint, pause, true, tx.Commit()
}

func readInstruction(r Record) string {
	if r.Cooperation.LookupEligible {
		return lookupHint
	}
	return evidenceHint
}
