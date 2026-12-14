package router

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	stepReadHandoff = "cooperation_read_handoff"
	stepHandoff     = "cooperation_write_handoff"
	stepRetry       = "cooperation_write_retry"
	stepCheck       = "cooperation_check_edits"
	stepReview      = "cooperation_review_checks"
)

// Scope nouns in a bounded edit do not establish a design task. Keep an
// unrelated architecture mention and any independent risk signal intact.
var architectureScope = regexp.MustCompile(`(新|旧|老|现有|当前|已有|原有)架构(下的?|里的?|中的?|上的?|的|内的?)`)
var localEdit = regexp.MustCompile(`补上|补齐|补充|只补|补到|加上|添加|新增|修改|修正|修复|替换|改成|改下|同步到|接入到`)
var designIntent = regexp.MustCompile(`设计|方案|分析|评估|排查|诊断|迁移|重构|架构图|演进|改造|选型|比较|对比|影响|风险|审查|验收|回滚|发布|部署|推送|为什么|如何|是否|原因|兼容|跨模块|重写|故障|架构师|删除|整体|架构调整|模块边界|分层|切换架构|重新架构|发版|` +
	`安全|权限|漏洞|鉴权|认证|授权|签名校验|注入|攻击|竞态|数据竞争|事务|一致性|幂等|数据丢失|` +
	`(?i:\b(design|review|analyze|analyse|debug|deploy|push|risk|security|migration|data race|authentication|authorization|transaction)\b)`)

func scopedArchitectureEdit(text string) bool {
	return strings.Contains(text, "架构") && architectureScope.MatchString(text) && boundedChange(text)
}

func boundedChange(text string) bool {
	if utf8.RuneCountInString(text) >= 1800 || !localEdit.MatchString(text) || designIntent.MatchString(text) {
		return false
	}
	remaining := architectureScope.ReplaceAllString(strings.ToLower(text), "")
	return !containsCJKTerm(remaining, complexCJK) && !complexWords.MatchString(remaining) && !explicitAnalysis.MatchString(remaining)
}

// Claude Code may append a separate system message after the results of
// a paused batch. Skip only hook metadata, never a new user turn or notice.
func (r Request) toolResultEnd() int {
	end := len(r.Messages) - 1
	for end >= 0 && r.Messages[end].Role == "system" {
		var v any
		if json.Unmarshal(r.Messages[end].Content, &v) != nil {
			break
		}
		text := strings.TrimSpace(plainText(v, "system"))
		if !strings.HasPrefix(text, "PreToolUse:") && !strings.HasPrefix(text, "PostToolUse:") {
			break
		}
		end--
	}
	return end
}

// Match the last complete round against tool IDs emitted by the immediately
// preceding main response. User text and tool output are not proof of a pause.
func (s *Store) executionStep(req Request, rec Record) string {
	if !req.CurrentNonText || req.CurrentUserText != "" || req.CooperationDelegated || req.ReviewerHandback != "" ||
		req.PendingHandback || req.ProtectHandbackHistory || len(req.ContinuationCalls) > 0 {
		return ""
	}
	end := req.toolResultEnd()
	tools := req.toolRound(end, true)
	if len(tools) == 0 || len(tools) > maxNotificationCalls {
		return ""
	}
	for _, tool := range tools {
		if tool != "Edit" && tool != "Write" && tool != "Bash" && !readTool(tool) {
			return ""
		}
	}
	rows, err := s.db.Query(`SELECT c.call,c.tool,c.signal,json_extract(r.payload,'$.decision.reasons[0]')
		FROM execution_calls c JOIN records r ON r.id=c.request AND r.session=c.session
		WHERE c.agent='' AND r.session=?1 AND r.prompt=?2 AND r.rowid=(
			SELECT rowid FROM records WHERE session=?1 AND prompt=?2 AND id<>?3 AND kind='inference'
			AND json_extract(payload,'$.request_class')='main' AND json_extract(payload,'$.agent_id')=''
			ORDER BY rowid DESC LIMIT 1)
		AND json_extract(r.payload,'$.cooperation.role')='coordinator'
		AND json_extract(r.payload,'$.http_status')=200 AND json_extract(r.payload,'$.complete')=1`, rec.Session, rec.Prompt, rec.ID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var step string
	count := 0
	bounded := boundedChange(req.Text)
	for rows.Next() {
		var call, tool, signal, previous string
		if rows.Scan(&call, &tool, &signal, &previous) != nil || tools[call] != tool {
			return ""
		}
		var candidate string
		switch {
		case tool == "Bash" && previous == stepCheck:
			candidate = stepReview
		case tool == "Bash":
			return ""
		case signal == "read_pause" && readTool(tool):
			candidate = stepReadHandoff
		case strings.HasPrefix(signal, "paused:"):
			candidate = stepHandoff
		case signal == "retry":
			candidate = stepRetry
		case signal == "direct" && bounded:
			candidate = stepCheck
		default:
			return ""
		}
		if step != "" && step != candidate {
			return ""
		}
		step = candidate
		count++
	}
	if rows.Err() != nil || count != len(tools) {
		return ""
	}
	// A local denial and the client's result must agree for every call.
	// A successful sibling may already have changed a file.
	failures := req.ToolFailureCount()
	if step == stepHandoff || step == stepRetry || step == stepReadHandoff {
		if failures != count {
			return ""
		}
	} else if req.ComplexContent || failures > 0 {
		return ""
	}
	return step
}

// Only an exact retry of a previously paused edit qualifies. The hash uses
// canonical JSON and is scoped by session, root prompt, tool and request.
func (s *Store) writeCheckpoint(e batchEvent, r Record, root string) (string, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	claim := func(stage string) (bool, error) {
		_, err := tx.Exec(`INSERT INTO execution_signals(session,prompt,stage,request,call,action)
			VALUES(?,?,?,?,?,'handoff') ON CONFLICT DO NOTHING`, e.Session, root, stage, r.ID, e.Call)
		if err != nil {
			return false, err
		}
		var owned bool
		err = tx.QueryRow("SELECT request=? AND action='handoff' FROM execution_signals WHERE session=? AND prompt=? AND stage=?", r.ID, e.Session, root, stage).Scan(&owned)
		return owned, err
	}
	first, err := claim("write")
	if err != nil {
		return "", false, err
	}
	// The claim takes the SQLite writer lock. A duplicate hook must reuse
	// the first decision and must not change which inputs count as a retry.
	var prior string
	err = tx.QueryRow(`SELECT signal FROM execution_calls WHERE session=? AND agent=''
		AND call=? AND tool=? AND request=?`, e.Session, e.Call, e.Tool, r.ID).Scan(&prior)
	if err != nil {
		return "", false, err
	}
	switch {
	case strings.HasPrefix(prior, "paused:"):
		return writeHint, true, nil
	case prior == "retry":
		return retryHint, true, nil
	case prior != "":
		return "", false, nil
	}
	digest := batchDigest(e.Input)
	hint, signal := "", "direct"
	if first {
		hint, signal = writeHint, "paused:"+digest
	} else if digest != "" && len(r.Decision.Reasons) > 0 && r.Decision.Reasons[0] == stepHandoff {
		var same bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM execution_signals a JOIN execution_calls c
			ON c.request=a.request AND c.session=a.session AND c.agent=''
			WHERE a.session=? AND a.prompt=? AND a.stage='write' AND a.action='handoff'
			AND c.tool=? AND c.signal=?)`, e.Session, root, e.Tool, "paused:"+digest).Scan(&same)
		if err != nil {
			return "", false, err
		}
		if same {
			retry, err := claim("write_retry")
			if err != nil {
				return "", false, err
			}
			if retry {
				hint, signal = retryHint, "retry"
			}
		}
	}
	result, err := tx.Exec(`UPDATE execution_calls SET signal=? WHERE session=? AND agent='' AND call=? AND tool=? AND request=?`,
		signal, e.Session, e.Call, e.Tool, r.ID)
	if err != nil {
		return "", false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return hint, hint != "", nil
}
