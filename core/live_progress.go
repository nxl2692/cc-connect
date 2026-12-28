package core

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const progressEventLimit = 96
const progressSessionLimit = 64

type ProgressEvent struct {
	Kind   string    `json:"kind"`
	Time   time.Time `json:"time"`
	Tool   string    `json:"tool,omitempty"`
	Text   string    `json:"text,omitempty"`
	Status string    `json:"status,omitempty"`
}

type ProgressSession struct {
	Key        string          `json:"key"`
	SessionID  string          `json:"session_id"`
	SessionKey string          `json:"session_key"`
	Name       string          `json:"name"`
	Platform   string          `json:"platform"`
	UserID     string          `json:"user_id"`
	UserName   string          `json:"user_name"`
	ChatName   string          `json:"chat_name"`
	Status     string          `json:"status"`
	StartedAt  time.Time       `json:"started_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
	Turn       uint64          `json:"turn"`
	ToolCount  int             `json:"tool_count"`
	Finished   bool            `json:"finished"`
	Request    string          `json:"request,omitempty"`
	Preview    string          `json:"preview,omitempty"`
	Result     string          `json:"result,omitempty"`
	Events     []ProgressEvent `json:"events,omitempty"`
	History    []HistoryEntry  `json:"history,omitempty"`
}

type progressRun struct {
	view       ProgressSession
	generation uint64
}

// A bounded, read-only projection of events the engine already consumes.
// It never reads AgentSession.Events itself, and never sends platform messages.
type progressStore struct {
	mu   sync.Mutex
	runs map[*Session]*progressRun
	seq  uint64
}

var progressSecretPattern = regexp.MustCompile(`(?i)((?:authorization:\s*bearer\s+)|(?:(?:api[_-]?key|token|secret|password)["']?\s*[:=]\s*["']?)|(?:--(?:api-key|token|secret|password)\s+))[^\s"',;]+`)

func progressText(text string, max int) string {
	return truncateIf(progressSecretPattern.ReplaceAllString(text, "${1}[REDACTED]"), max)
}

// ProgressQueuedRequest is a read-only view of a pending inbound request.
// Position is within its own serialized session queue, not a global rank.
type ProgressQueuedRequest struct {
	Key        string     `json:"key"`
	QueueKey   string     `json:"queue_key"`
	SessionKey string     `json:"session_key"`
	Platform   string     `json:"platform"`
	UserID     string     `json:"user_id"`
	UserName   string     `json:"user_name"`
	ChatName   string     `json:"chat_name"`
	Request    string     `json:"request"`
	Position   int        `json:"position"`
	QueuedAt   *time.Time `json:"queued_at,omitempty"`
	ImageCount int        `json:"image_count"`
	FileCount  int        `json:"file_count"`
	Status     string     `json:"status"`
}

func (p *progressStore) nextQueueKey() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	return fmt.Sprintf("queued-%d", p.seq)
}

// Read the actual pending slice so starts, drops, and cancellations disappear
// immediately. Never acquire interactiveMu, which is held across agent startup.
func (e *Engine) progressQueue(user, platform string) []ProgressQueuedRequest {
	rows := make([]ProgressQueuedRequest, 0)
	for queueKey, state := range e.usage.observedStates() {
		state.mu.Lock()
		var pending []queuedMessage
		var statuses []queueChoiceState
		if !state.stopped {
			pending = append(pending, state.pendingMessages...)
			for _, q := range pending {
				statuses = append(statuses, queueEntryStatus(q))
			}
		}
		state.mu.Unlock()
		for i, q := range pending {
			if (user != "" && q.userID != user) || (platform != "" && q.msgPlatform != platform) {
				continue
			}
			key := q.progressKey
			if key == "" {
				key = fmt.Sprintf("queued:%s:%d", queueKey, i)
			}
			row := ProgressQueuedRequest{
				Key: key, QueueKey: queueKey, SessionKey: q.msgSessionKey,
				Platform: q.msgPlatform, UserID: q.userID, UserName: q.userName, ChatName: q.chatName,
				Request: progressText(requestSummary(q.content, q.images, q.files), 1000), Position: i + 1,
				ImageCount: len(q.images), FileCount: len(q.files),
				Status: string(statuses[i]),
			}
			if !q.queuedAt.IsZero() {
				queuedAt := q.queuedAt
				row.QueuedAt = &queuedAt
			}
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].QueueKey != rows[j].QueueKey {
			return rows[i].QueueKey < rows[j].QueueKey
		}
		return rows[i].Position < rows[j].Position
	})
	return rows
}

func (p *progressStore) begin(msg *Message, session *Session, gen uint64, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runs == nil {
		p.runs = make(map[*Session]*progressRun)
	}
	p.seq++
	key := fmt.Sprintf("live-%d", p.seq)
	turn := uint64(1)
	if old := p.runs[session]; old != nil {
		key, turn = old.view.Key, old.view.Turn+1
	}
	p.runs[session] = &progressRun{generation: gen, view: ProgressSession{
		Key: key, SessionID: session.ID, SessionKey: msg.SessionKey, Name: session.GetName(),
		Platform: msg.Platform, UserID: msg.UserID, UserName: msg.UserName, ChatName: msg.ChatName,
		Status: "starting", StartedAt: now, UpdatedAt: now, Turn: turn,
		Request: progressText(requestSummary(msg.Content, msg.Images, msg.Files), 1000), Events: []ProgressEvent{},
	}}
	p.pruneLocked()
}

func (p *progressStore) beginQueued(q queuedMessage, session *Session, gen uint64, now time.Time) {
	p.begin(&Message{Platform: q.msgPlatform, UserID: q.userID, UserName: q.userName, ChatName: q.chatName, SessionKey: q.msgSessionKey, Content: q.content, Images: q.images, Files: q.files}, session, gen, now)
}

func (p *progressStore) pruneLocked() {
	for len(p.runs) > progressSessionLimit {
		var oldest *Session
		var timestamp time.Time
		for session, run := range p.runs {
			if run.view.Finished && (oldest == nil || run.view.UpdatedAt.Before(timestamp)) {
				oldest, timestamp = session, run.view.UpdatedAt
			}
		}
		if oldest == nil {
			return
		} // retain all in-flight sessions
		delete(p.runs, oldest)
	}
}

func (p *progressStore) observe(session *Session, gen uint64, event Event, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := p.runs[session]
	if run == nil || run.generation != gen || run.view.Finished {
		return
	}
	v := &run.view
	item := ProgressEvent{Kind: string(event.Type), Time: now, Tool: progressText(event.ToolName, 100)}
	switch event.Type {
	case EventCommentary:
		v.Status = "working"
		item.Text = publicProgressNote(event.Content)
	case EventThinking:
		v.Status = "thinking" // status only; never retain private reasoning payloads
	case EventToolUse:
		v.Status = "working"
		v.ToolCount++
		item.Text = progressText(event.ToolInput, 1000)
	case EventToolResult:
		v.Status = "working"
		item.Text = progressText(event.ToolResult, 1500)
		item.Status = progressText(event.ToolStatus, 60)
	case EventText:
		v.Status = "responding"
		preview := []rune(v.Preview + event.Content)
		if len(preview) > 16000 {
			preview = preview[len(preview)-16000:]
		}
		v.Preview = string(preview)
		v.UpdatedAt = now
		return
	case EventHookRejected:
		v.Preview = ""
		v.Status = "working"
	case EventPermissionRequest:
		v.Status = "waiting_permission"
	case EventUserInputRequest:
		v.Status = "waiting_input"
	case EventError:
		v.Status, v.Finished = "error", true
		item.Text = event.Content
		if event.Error != nil {
			item.Text = event.Error.Error()
		}
		item.Text = progressText(item.Text, 1500)
	case EventResult:
		return // terminal text is recorded after the engine resolves the final answer
	default:
		return
	}
	v.UpdatedAt = now
	if item.Kind == string(EventThinking) && len(v.Events) > 0 && v.Events[len(v.Events)-1].Kind == item.Kind {
		return
	}
	v.Events = append(v.Events, item)
	if len(v.Events) > progressEventLimit {
		v.Events = append([]ProgressEvent(nil), v.Events[len(v.Events)-progressEventLimit:]...)
	}
}

func (p *progressStore) resume(session *Session, gen uint64, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if run := p.runs[session]; run != nil && run.generation == gen && !run.view.Finished {
		run.view.Status, run.view.UpdatedAt = "working", now
	}
}

func (p *progressStore) noteSupplement(session *Session, turn uint64, content string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := p.runs[session]
	if run == nil || run.view.Turn != turn {
		return
	}
	run.view.Events = append(run.view.Events, ProgressEvent{Kind: "user_input", Time: now, Text: progressText(content, 1500)})
	if len(run.view.Events) > progressEventLimit {
		run.view.Events = append([]ProgressEvent(nil), run.view.Events[len(run.view.Events)-progressEventLimit:]...)
	}
}

func (p *progressStore) result(session *Session, gen uint64, content string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := p.runs[session]
	if run == nil || run.generation != gen {
		return
	}
	v := &run.view
	v.Status, v.Finished, v.UpdatedAt = "completed", true, now
	if isSilentReply(content) {
		content = ""
	}
	v.Result = progressText(content, 32000)
	v.Preview = ""
	p.pruneLocked()
}

func (p *progressStore) end(session *Session, gen uint64, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if run := p.runs[session]; run != nil && run.generation == gen && !run.view.Finished {
		run.view.Status, run.view.Finished, run.view.UpdatedAt = "interrupted", true, now
	}
	p.pruneLocked()
}

type progressCopy struct {
	view       ProgressSession
	session    *Session
	generation uint64
}

func (p *progressStore) snapshot() []progressCopy {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := make([]progressCopy, 0, len(p.runs))
	for session, run := range p.runs {
		v := run.view
		v.Events = append([]ProgressEvent{}, v.Events...)
		rows = append(rows, progressCopy{v, session, run.generation})
	}
	return rows
}

// No Bridge connection, agent process, or new request is created by this GET.
func (m *ManagementServer) handleProjectProgress(w http.ResponseWriter, r *http.Request, e *Engine) {
	w.Header().Set("Cache-Control", "no-store")
	if m.token == "" {
		mgmtError(w, http.StatusForbidden, "progress requires a management token")
		return
	}
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	rows := e.progress.snapshot()
	seen := make(map[*Session]bool)
	for i := range rows {
		row := &rows[i]
		seen[row.session] = true
		row.session.mu.Lock()
		active := row.session.busy && row.session.lockGen == row.generation
		row.session.mu.Unlock()
		if !row.view.Finished && !active {
			row.view.Status, row.view.Finished = "interrupted", true
		}
	}
	idToKey, _ := e.sessions.SessionKeyMap()
	for _, session := range e.sessions.AllSessions() {
		if seen[session] {
			continue
		}
		key := idToKey[session.ID]
		v := ProgressSession{Key: "saved:" + session.ID, SessionID: session.ID, SessionKey: key, Name: session.GetName(), Status: "idle", Finished: true, UpdatedAt: session.GetUpdatedAt()}
		parts := strings.SplitN(key, ":", 3)
		if len(parts) > 0 {
			v.Platform = parts[0]
		}
		if len(parts) == 3 {
			v.UserID = parts[2]
		}
		if meta := e.sessions.GetUserMeta(key); meta != nil {
			v.UserName, v.ChatName = meta.UserName, meta.ChatName
		}
		rows = append(rows, progressCopy{view: v, session: session})
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i].view, rows[j].view
		if a.Finished != b.Finished {
			return !a.Finished
		}
		return a.UpdatedAt.After(b.UpdatedAt)
	})
	filtered := rows[:0]
	for _, row := range rows {
		if user := r.URL.Query().Get("user"); user != "" && row.view.UserID != user {
			continue
		}
		if platform := r.URL.Query().Get("platform"); platform != "" && row.view.Platform != platform {
			continue
		}
		filtered = append(filtered, row)
	}
	rows = filtered
	var selected *ProgressSession
	list := make([]ProgressSession, 0, len(rows))
	wanted := r.URL.Query().Get("key")
	for _, row := range rows {
		v := row.view
		if selected == nil && (wanted == "" || v.Key == wanted || wanted == "saved:"+v.SessionID) {
			history := row.session.GetHistory(50)
			for i := range history {
				history[i].Content = progressText(history[i].Content, 32000)
			}
			v.History = history
			selected = &v
		}
		summary := row.view
		summary.Events, summary.History = nil, nil
		summary.Preview, summary.Result = "", ""
		list = append(list, summary)
	}
	if wanted != "" && selected == nil {
		mgmtError(w, http.StatusNotFound, "progress session not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	mgmtJSON(w, http.StatusOK, map[string]any{"sampled_at": time.Now(), "sessions": list, "selected": selected, "read_only": true, "queue": e.progressQueue(r.URL.Query().Get("user"), r.URL.Query().Get("platform"))})
}
