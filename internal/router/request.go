package router

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	_ "golang.org/x/image/webp"
)

type Request struct {
	// Waiting for a hand-back can expire; switching its locked history still
	// requires fresh evidence. A local return is scoped to this prompt and round.
	ProtectHandbackHistory bool
	LocalWorkerReturned    bool

	Model                string
	RequestClass         string
	CooperationRole      string
	CooperationDelegated bool
	// An executor receipt matched the current tool-result round.
	ExecutorReturned     bool
	KeepLowReviewHistory bool
	CurrentUserText      string
	CooperationFollowup  string
	ExecutionStep        string
	Raw                  []byte
	Fields               map[string]json.RawMessage
	Messages             []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	Stream            bool
	Tokens            int
	MaxTokens         int
	Text              string
	RecentText        string
	HasHistory        bool
	Protected         bool
	ComplexContent    bool
	CurrentNonText    bool
	ToolErrors        int
	CacheEnabled      bool
	Cache1h           bool
	Prefixes          []string
	PrefixTokens      []int
	CacheBreakpoints  []bool
	SectionEnds       []int // last prefix index of the tools and system sections
	CacheableTokens   int
	TaskExtraction    string
	ReminderBlocks    int
	ContinuationCalls []string
	HandbackAgents    []string
	ReviewerHandback  string
	PendingHandback   bool
	ProtectionReasons []string
	CacheShape        map[string]string
	NonPromptBytes    int
	media             mediaEstimate
}

// Anthropic-compatible vision uses 28-pixel patches. Unknown model aliases
// use the high-resolution budget unless their provider specifies standard.
const (
	imageTokenAllowance   = 4784
	pdfPageTokenAllowance = 4600
)

func imageTokens(data, resolution string) int {
	edge, limit := 2576, imageTokenAllowance
	if resolution == "standard" {
		edge, limit = 1568, 1568
	}
	reader := base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))
	cfg, _, err := image.DecodeConfig(io.LimitReader(reader, 1<<20))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return limit
	}
	long, short := max(cfg.Width, cfg.Height), min(cfg.Width, cfg.Height)
	// Fit the longest edge while preserving aspect ratio. Rounding up each
	// patch count also budgets for padding on dimensions not divisible by 28.
	patches := func(edge int) int {
		denom := int64(long) * 28
		shortPatches := (int64(edge)*int64(short) + denom - 1) / denom
		return ((edge + 27) / 28) * int(shortPatches)
	}
	edge = min(edge, long)
	if patches(edge) > limit {
		edge = sort.Search(edge, func(i int) bool { return patches(i+1) > limit })
	}
	return patches(edge)
}

var pdfPageObject = regexp.MustCompile(`/Type\s*/Page\b`)

type mediaEstimate struct {
	bytes, tokens int
	resolution    string
	pdfs          map[string]int // replayed history repeats the same payload
}

// walk follows scanContent's traversal so prefix and request estimates agree.
func (m *mediaEstimate) walk(v any) {
	switch x := v.(type) {
	case map[string]any:
		m.add(x)
		for key, child := range x {
			if key != "input" && key != "input_schema" && key != "metadata" {
				m.walk(child)
			}
		}
	case []any:
		for _, child := range x {
			m.walk(child)
		}
	}
}

// add counts one content block. Anything it cannot size keeps the byte estimate.
func (m *mediaEstimate) add(block map[string]any) {
	src, _ := block["source"].(map[string]any)
	data, _ := src["data"].(string)
	if src["type"] != "base64" || data == "" {
		return
	}
	tokens := 0
	switch block["type"] {
	case "image":
		m.bytes += len(data)
		m.tokens += imageTokens(data, m.resolution)
		return
	case "document":
		if src["media_type"] == "application/pdf" {
			tokens = m.pdfTokens(data)
		}
	}
	if tokens > 0 {
		m.bytes += len(data)
		m.tokens += min(tokens, len(data)/2+1)
	}
}

func (m *mediaEstimate) pdfTokens(data string) int {
	if tokens, ok := m.pdfs[data]; ok {
		return tokens
	}
	tokens := 0
	// Pages inside compressed object streams are invisible to a byte scan.
	if pdf, err := base64.StdEncoding.DecodeString(data); err == nil && !bytes.Contains(pdf, []byte("/ObjStm")) {
		tokens = len(pdfPageObject.FindAllIndex(pdf, -1)) * pdfPageTokenAllowance
	}
	if m.pdfs == nil {
		m.pdfs = map[string]int{}
	}
	m.pdfs[data] = tokens
	return tokens
}

func ParseRequest(raw []byte) (Request, error) {
	return parseRequest(raw, "")
}

func parseRequest(raw []byte, imageResolution string) (Request, error) {
	r := Request{Raw: raw, media: mediaEstimate{resolution: imageResolution}}
	if _, err := ReplaceModel(raw, "validation"); err != nil {
		return r, err
	}
	if err := json.Unmarshal(raw, &r.Fields); err != nil {
		return r, err
	}
	json.Unmarshal(r.Fields["model"], &r.Model)
	if err := json.Unmarshal(r.Fields["messages"], &r.Messages); err != nil || len(r.Messages) == 0 {
		return r, errors.New("messages must be a nonempty array")
	}
	if b, ok := r.Fields["stream"]; ok {
		if err := json.Unmarshal(b, &r.Stream); err != nil {
			return r, err
		}
	}
	if b, ok := r.Fields["max_tokens"]; ok {
		if json.Unmarshal(b, &r.MaxTokens) != nil || r.MaxTokens <= 0 {
			return r, errors.New("max_tokens must be positive")
		}
	}
	var recent []string
	// Only the current turn after the last assistant reply can establish ownership.
	// Earlier notifications remain in Claude's replayed conversation history.
	turnStart := len(r.Messages)
	for turnStart > 0 && (r.Messages[turnStart-1].Role == "user" || r.Messages[turnStart-1].Role == "system") {
		turnStart--
	}
	var notice continuationNotice
	notificationOnly := true
	for i, m := range r.Messages {
		if m.Role == "assistant" {
			r.HasHistory = true
		}
		var content any
		if err := json.Unmarshal(m.Content, &content); err != nil {
			return r, err
		}
		if i >= turnStart && m.Role == "user" {
			if blocks, ok := content.([]any); ok {
				for _, block := range blocks {
					obj, _ := block.(map[string]any)
					if obj["type"] != "text" {
						r.CurrentNonText = true
					}
				}
			}
		}
		texts, removed := taskText(plainText(content, m.Role))
		r.ReminderBlocks += removed
		if m.Role == "user" && texts != "" {
			r.Text = texts
			if i >= turnStart {
				r.CurrentUserText = texts
			}
		}
		if i >= turnStart && notificationOnly {
			notificationOnly = notice.add(m.Role, content)
		}
		// Native system notifications and hook hints are infrastructure messages,
		// not task complexity evidence for the paid classifier.
		if texts != "" && (m.Role == "user" || m.Role == "assistant") {
			recent = append(recent, m.Role+": "+texts)
		}
	}
	if notificationOnly {
		if notice.hasNotification && len(notice.peers) == 0 {
			r.ContinuationCalls = notice.calls
		} else if len(notice.calls) == 0 && len(notice.peers) == 1 {
			r.ReviewerHandback = notice.peers[0]
		} else if len(notice.calls) == 0 && len(notice.peers) > 1 {
			r.HandbackAgents = notice.peers
			r.PendingHandback = true
			r.ProtectHandbackHistory = true
		}
	}
	// Inspect all fields for cache hints and unsupported server state.
	var all any
	json.Unmarshal(raw, &all)
	scanContent(all, &r)
	r.TaskExtraction = "last_user_text"
	if r.ReminderBlocks > 0 {
		r.TaskExtraction = "system_reminders_removed"
	}
	if r.Text == "" {
		r.TaskExtraction = "no_task_text"
	}
	r.RecentText = strings.Join(recent, "\n")
	r.RecentText = tailChars(r.RecentText, 24000)
	r.buildPrefixes()
	return r, nil
}
func scanContent(v any, r *Request) {
	switch x := v.(type) {
	case map[string]any:
		if _, ok := x["cache_control"]; ok {
			r.CacheEnabled = true
		}
		if ttl, ok := x["ttl"].(string); ok && ttl == "1h" {
			r.Cache1h = true
		}
		if t, ok := x["type"].(string); ok {
			switch t {
			case "thinking", "redacted_thinking", "server_tool_use", "web_search_tool_result", "code_execution_tool_result", "mcp_tool_use", "mcp_tool_result", "container_upload":
				r.Protected = true
				found := false
				for _, reason := range r.ProtectionReasons {
					if reason == t {
						found = true
					}
				}
				if !found {
					r.ProtectionReasons = append(r.ProtectionReasons, t)
				}
			case "image", "document", "search_result":
				r.ComplexContent = true
				r.media.add(x)
			}
		}
		for key, v := range x {
			if key == "input" || key == "input_schema" || key == "metadata" {
				continue
			}
			scanContent(v, r)
		}
	case []any:
		for _, v := range x {
			scanContent(v, r)
		}
	}
}

// Claude Code embeds project instructions in user messages. Exclude only the
// recognized wrapper from routing features; Raw is never changed. An unfinished
// reminder is also excluded, rather than treating its contents as a new task.
var reminderStart = regexp.MustCompile(`<system-reminder(?:\s+[^>]*)?>`)

func taskText(text string) (string, int) {
	var out strings.Builder
	removed := 0
	for {
		span := reminderStart.FindStringIndex(text)
		if span == nil {
			out.WriteString(text)
			break
		}
		out.WriteString(text[:span[0]])
		removed++
		text = text[span[1]:]
		end := strings.Index(text, "</system-reminder>")
		if end < 0 {
			break
		}
		out.WriteByte('\n')
		text = text[end+len("</system-reminder>"):]
	}
	return strings.TrimSpace(out.String()), removed
}

func tailChars(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[len(r)-max:])
}
func plainText(v any, role string) string {
	userText := func(text string) string {
		if role == "user" {
			_, remaining := splitReviewerHandback(text)
			return remaining
		}
		return text
	}
	switch x := v.(type) {
	case string:
		return userText(x)
	case []any:
		var out []string
		for _, v := range x {
			if b, ok := v.(map[string]any); ok && b["type"] == "text" {
				if s, ok := b["text"].(string); ok {
					out = append(out, userText(s))
				}
			}
		}
		return strings.Join(out, "\n")
	}
	return ""
}

// ReplaceModel preserves all original bytes except the top-level model string.
// Duplicate root fields are rejected to avoid inconsistent routing/parsing.
func ReplaceModel(raw []byte, model string) ([]byte, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return nil, errors.New("body must be a JSON object")
	}
	seen := map[string]bool{}
	start, end := -1, -1
	for d.More() {
		t, err = d.Token()
		if err != nil {
			return nil, err
		}
		key, ok := t.(string)
		if !ok {
			return nil, errors.New("invalid object key")
		}
		if seen[key] {
			return nil, fmt.Errorf("duplicate field %s", key)
		}
		seen[key] = true
		before := int(d.InputOffset())
		var v json.RawMessage
		if err = d.Decode(&v); err != nil {
			return nil, err
		}
		if key == "model" {
			var name string
			if json.Unmarshal(v, &name) != nil || name == "" {
				return nil, errors.New("model must be a nonempty string")
			}
			start = before
			for start < len(raw) && (raw[start] == ':' || raw[start] == ' ' || raw[start] == '\n' || raw[start] == '\r' || raw[start] == '\t') {
				start++
			}
			end = int(d.InputOffset())
		}
	}
	if _, err = d.Token(); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing JSON")
	}
	if start < 0 {
		return nil, errors.New("model is required")
	}
	value, _ := json.Marshal(model)
	out := make([]byte, 0, len(raw)+len(value))
	out = append(out, raw[:start]...)
	out = append(out, value...)
	out = append(out, raw[end:]...)
	return out, nil
}
func (r Request) ToolFailureCount() int {
	end := r.toolResultEnd()
	if end < 0 {
		return 0
	}
	var blocks []struct {
		Type    string `json:"type"`
		IsError bool   `json:"is_error"`
	}
	json.Unmarshal(r.Messages[end].Content, &blocks)
	n := 0
	for _, b := range blocks {
		if b.Type == "tool_result" && b.IsError {
			n++
		}
	}
	return n
}

// Fingerprinting is separate from forwarding: moving cache breakpoints should
// not hide reusable history. The estimate still needs provider usage evidence.
func fingerprintJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	var tree any
	json.Unmarshal(raw, &tree)
	normalizeCacheMarkers(tree)
	result, _ := json.Marshal(tree)
	return result
}
func normalizeCacheMarkers(v any) {
	switch x := v.(type) {
	case map[string]any:
		_, role := x["role"]
		_, schema := x["input_schema"]
		t, _ := x["type"].(string)
		switch t {
		case "text", "image", "document", "tool_use", "tool_result", "thinking":
			role = true
		}
		if role || schema {
			delete(x, "cache_control")
		}
		for k, child := range x {
			if k != "input" && k != "input_schema" {
				normalizeCacheMarkers(child)
			}
		}
	case []any:
		for _, child := range x {
			normalizeCacheMarkers(child)
		}
	}
}
