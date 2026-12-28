package core

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ProgressReplyPlatform manages a delayed progress message for one turn.
// Unlike rich cards this never receives raw agent events.
type ProgressReplyPlatform interface {
	StartProgressReply(context.Context, any, time.Time, Language) ProgressReply
}

type ProgressReply interface {
	Update(summary string)
	// Finish closes the progress message with status. A nonempty answer
	// is a separate reply. Return false to request ordinary delivery of
	// the answer, or of the status when there is no answer.
	Finish(status, answer string) bool
}

type turnProgress struct {
	mu        sync.Mutex
	reply     ProgressReply
	tr        *I18n
	narration string
	noteSeq   int
	active    []progressStep
	completed []MsgKey
}

type progressStep struct {
	id        string
	noteSeq   int
	now, done MsgKey
}

func (e *Engine) startTurnProgress(p Platform, rc any, started time.Time) *turnProgress {
	provider, ok := p.(ProgressReplyPlatform)
	if !ok || !e.display.FinalOnly {
		return nil
	}
	lang := e.i18n.CurrentLang()
	reply := provider.StartProgressReply(e.ctx, rc, started, lang)
	if reply == nil {
		return nil
	}
	return &turnProgress{reply: reply, tr: NewI18n(lang)}
}

// Only use short, plain, explicitly public narration. Discard the whole
// note if it looks like a path, command, identifier, link or credential.
var unsafeProgressNote = regexp.MustCompile("(?i)[@＠#<>/\\\\\x60=|{}$\\[\\]_*]|[0-9]{5}|[a-z0-9-]{22}|(?:[0-9]+\\.){2}|https?:|www\\.|\\b(?:bearer|password|secret|token|authorization|cookie|credential|api.?key|curl|sudo|kubectl)\\b|密码|密钥|秘钥|令牌|凭证|口令|验证码|私钥|密碼|權杖")

func publicProgressNote(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 900 || unsafeProgressNote.MatchString(text) || isSilentReply(text) || isEllipsisOnly(text) {
		return ""
	}
	if end := strings.IndexAny(text, "。！？\n"); end >= 0 {
		_, size := utf8.DecodeRuneInString(text[end:])
		text = strings.TrimSpace(text[:end+size])
	}
	if utf8.RuneCountInString(text) > 96 {
		return ""
	}
	return strings.Join(strings.Fields(text), " ")
}

func classifyProgressStep(ev Event) progressStep {
	name := strings.ToLower(ev.ToolName)
	// Inspect the tool name only for remote calls, never their arguments.
	if name == "mcp" {
		first, _, _ := strings.Cut(ev.ToolInput, "\n")
		name = strings.ToLower(first)
	} else if name == "bash" || name == "shell" {
		name = strings.ToLower(truncateIf(ev.ToolInput, 512))
	}
	has := func(words ...string) bool {
		for _, word := range words {
			if strings.Contains(name, word) {
				return true
			}
		}
		return false
	}
	s := progressStep{id: ev.RequestID, now: MsgProgressWork}
	switch {
	case has("aggregate_logs", "query_logs", "search_logs", "query_loki", "get_logs", "log_query", "kubectl logs", "journalctl ", ".log ", ".log'", "tail -") || strings.HasSuffix(name, ".log"):
		s.now, s.done = MsgProgressLogs, MsgProgressLogsDone
	case has("prometheus", "metrics", "promql"):
		s.now, s.done = MsgProgressMetrics, MsgProgressMetricsDone
	case has("go test ", "pytest", "mvn test", "gradlew test", "npm test", "pnpm test"):
		s.now, s.done = MsgProgressTests, MsgProgressTestsDone
	case has("read_file", "get_file", "search_code", "git diff", "git show", "rg ", "grep ", "sed -n", "cat ", "readfile") || name == "read":
		s.now, s.done = MsgProgressCode, MsgProgressCodeDone
	case has("search", "lookup", "get_issue", "get_page", "query"):
		s.now = MsgProgressLookup
	}
	return s
}

// A foreground turn may move to the background between two agent events.
// Stop the scheduled heartbeat immediately, including when the agent is quiet.
func (s *interactiveState) bindProgress(t *turnProgress) {
	s.mu.Lock()
	s.liveProgress = t
	muted := s.backgroundState()
	s.mu.Unlock()
	if muted {
		t.background()
	}
}
func (t *turnProgress) background() {
	if t != nil {
		t.finish(t.tr.T(MsgProgressLater), "")
	}
}

func (t *turnProgress) observe(ev Event) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.reply == nil {
		return
	}
	switch ev.Type {
	case EventCommentary:
		t.noteSeq++
		t.narration = publicProgressNote(ev.Content)
	case EventToolUse:
		step := classifyProgressStep(ev)
		step.noteSeq = t.noteSeq
		// Some adapters do not report a matching completion for every tool.
		if len(t.active) >= 32 {
			t.active = t.active[1:]
		}
		t.active = append(t.active, step)
	case EventToolResult:
		i := slices.IndexFunc(t.active, func(s progressStep) bool { return s.id == ev.RequestID })
		if i < 0 {
			return
		}
		step := t.active[i]
		t.active = slices.Delete(t.active, i, i+1)
		if step.noteSeq == t.noteSeq && (step.done != "" || ev.ToolSuccess != nil && !*ev.ToolSuccess) {
			t.narration = ""
		}
		if step.done != "" && ev.ToolSuccess != nil && *ev.ToolSuccess && !slices.Contains(t.completed, step.done) {
			t.completed = append(t.completed, step.done)
			if len(t.completed) > 2 {
				t.completed = t.completed[1:]
			}
		}
	case EventPermissionRequest, EventUserInputRequest:
		t.narration = ""
		t.reply.Update(t.tr.T(MsgProgressWait))
		return
	default:
		return
	}
	t.render()
}

func (t *turnProgress) render() {
	lines := make([]string, 0, 4)
	for _, done := range t.completed {
		lines = append(lines, "✓ "+t.tr.T(done))
	}
	if t.narration != "" {
		lines = append(lines, t.narration)
	} else if len(t.active) > 0 {
		lines = append(lines, t.tr.T(t.active[len(t.active)-1].now))
	} else {
		lines = append(lines, t.tr.T(MsgProgressAnalyze))
	}
	t.reply.Update(strings.Join(lines, "\n"))
}

func (t *turnProgress) resume() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.reply != nil {
		t.render()
	}
}

func (t *turnProgress) finish(status, answer string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	reply := t.reply
	t.reply = nil
	t.mu.Unlock()
	if reply == nil {
		return false
	}
	return reply.Finish(status, answer)
}
