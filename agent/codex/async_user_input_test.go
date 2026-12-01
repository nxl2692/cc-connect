package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestAppServerSession_SteerAttachmentsStagesActualFilesAndImages(t *testing.T) {
	s := &appServerSession{ctx: context.Background(), currentTurn: "active", workDir: t.TempDir(), pending: make(map[int64]chan rpcResponseEnvelope)}
	s.threadID.Store("parent")
	w := &asyncSteerWriter{s: s}
	s.stdin = w
	files := []core.FileAttachment{{FileName: "trace.har", Data: []byte(`{"log":{"entries":[]}}`)}}
	images := []core.ImageAttachment{{MimeType: "image/png", Data: []byte("image bytes")}}
	outcome, err := s.SteerTurnWithAttachments("active", "inspect updateStatus", "upload", images, files)
	if err != nil || outcome != core.TurnSteerAccepted || w.request.Method != "turn/steer" {
		t.Fatalf("attachment steering: %v %v", outcome, err)
	}
	input := w.request.Params["input"].([]any)
	paths, _ := filepath.Glob(filepath.Join(s.workDir, ".cc-connect", "attachments", "upload", "*"))
	if len(paths) != 1 || len(input) != 2 || !strings.Contains(input[0].(map[string]any)["text"].(string), paths[0]) {
		t.Fatalf("file reference missing: paths=%v input=%v", paths, input)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil || string(data) != string(files[0].Data) {
		t.Fatal("file content was not staged intact")
	}
	im := input[1].(map[string]any)
	data, err = os.ReadFile(im["path"].(string))
	if err != nil || im["type"] != "localImage" || string(data) != string(images[0].Data) || s.ActiveTurnID() != "active" {
		t.Fatal("image input missing or steering changed the active turn")
	}

	// A local write failure is a definite rejection, never a text-only RPC.
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.workDir = blocked
	w.request.ID = 0
	outcome, err = s.SteerTurnWithAttachments("active", "retry", "upload", nil, files)
	if err == nil || outcome != core.TurnSteerRejected || w.request.ID != 0 {
		t.Fatal("failed attachment was silently sent as plain text")
	}
}

func TestAppServerSession_AsyncUserInputSurvivesToolBoundary(t *testing.T) {
	s := &appServerSession{events: make(chan core.Event, 8)}
	s.handleItemCompleted(map[string]any{
		"type": "agentMessage", "id": "question-1", "delivery": "async",
		"text":      "Which database?\n- PostgreSQL\n- SQLite",
		"questions": []any{map[string]any{"title": "Which database?", "options": []any{"PostgreSQL", "SQLite"}}},
	})
	s.handleItemStarted(map[string]any{"type": "commandExecution", "command": "pwd"})
	question := <-s.events
	if question.Type != core.EventUserInputRequest || question.RequestID != "question-1" {
		t.Fatalf("first event = %#v, want immediate async question", question)
	}
	if len(question.Questions) != 1 || question.Questions[0].Options[1].Label != "SQLite" {
		t.Fatalf("questions = %#v", question.Questions)
	}
	if event := <-s.events; event.Type != core.EventToolUse {
		t.Fatalf("next event = %#v, question must not become thinking", event)
	}
	if len(s.pendingMsgs) != 0 {
		t.Fatalf("async question was buffered as ordinary text: %v", s.pendingMsgs)
	}
}

func TestAppServerSession_AsyncUserInputFreeTextAndFallback(t *testing.T) {
	s := &appServerSession{events: make(chan core.Event, 4)}
	s.handleItemCompleted(map[string]any{
		"type": "agentMessage", "id": "free", "delivery": "async", "text": "Your preference?",
		"questions": []any{map[string]any{"title": "Your preference?"}},
	})
	if event := <-s.events; event.Type != core.EventUserInputRequest || len(event.Questions[0].Options) != 0 {
		t.Fatalf("free-text question = %#v", event)
	}
	s.handleItemCompleted(map[string]any{
		"type": "agentMessage", "delivery": "async", "text": "Please reply in chat.", "questions": "invalid",
	})
	if event := <-s.events; event.Type != core.EventText || event.Content != "Please reply in chat." {
		t.Fatalf("fallback = %#v", event)
	}
}

func TestAppServerSession_AsyncUserInputIgnoresChildThread(t *testing.T) {
	s := &appServerSession{events: make(chan core.Event, 4)}
	s.threadID.Store("parent")
	s.handleNotification("item/completed", json.RawMessage(`{"threadId":"child","item":{"type":"agentMessage","id":"child-question","delivery":"async","text":"Child question","questions":[{"title":"Child question"}]}}`))
	if len(s.events) != 0 {
		t.Fatal("child question leaked to parent")
	}
}

type asyncSteerWriter struct {
	s          *appServerSession
	result     string
	err        *rpcError
	afterWrite func()
	request    struct {
		ID     int64          `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
}

func (w *asyncSteerWriter) Write(p []byte) (int, error) {
	if err := json.Unmarshal(p, &w.request); err != nil {
		return 0, err
	}
	if w.afterWrite != nil {
		w.afterWrite()
		return len(p), nil
	}
	result := w.result
	if result == "" {
		result = `{"turnId":"active"}`
	}
	w.s.handleResponse(rpcResponseEnvelope{ID: w.request.ID, Result: json.RawMessage(result), Error: w.err})
	return len(p), nil
}

func TestAppServerSession_SteerTurnRejectsChangedTurnAndClassifiesDelivery(t *testing.T) {
	for _, tc := range []struct {
		name             string
		result           string
		rpcErr           *rpcError
		cancelAfterWrite bool
		want             core.TurnSteerOutcome
	}{
		{"accepted", "", nil, false, core.TurnSteerAccepted},
		{"rejected", "", &rpcError{Code: -32600, Message: "turn mismatch"}, false, core.TurnSteerRejected},
		{"internal_error", "", &rpcError{Code: -32603, Message: "internal error"}, false, core.TurnSteerUnknown},
		{"unexpected_response", `{"turnId":"another"}`, nil, false, core.TurnSteerUnknown},
		{"connection_lost", "", nil, true, core.TurnSteerUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := &appServerSession{ctx: ctx, currentTurn: "active", pending: make(map[int64]chan rpcResponseEnvelope)}
			s.threadID.Store("parent")
			w := &asyncSteerWriter{s: s, result: tc.result, err: tc.rpcErr}
			if tc.cancelAfterWrite {
				w.afterWrite = cancel
			}
			s.stdin = w
			if outcome, err := s.SteerTurn("old", "must not enter the new turn"); outcome != core.TurnSteerRejected || err != nil || w.request.ID != 0 {
				t.Fatalf("stale turn was sent: %v %v %+v", outcome, err, w.request)
			}
			outcome, err := s.SteerTurn("active", "supplement")
			if outcome != tc.want || (err == nil) != (tc.want == core.TurnSteerAccepted) {
				t.Fatalf("SteerTurn = %v, %v; want %v", outcome, err, tc.want)
			}
		})
	}
}
func (*asyncSteerWriter) Close() error { return nil }

func TestAppServerSession_SteerUserInputUsesActiveTurn(t *testing.T) {
	s := &appServerSession{ctx: context.Background(), currentTurn: "active", pending: make(map[int64]chan rpcResponseEnvelope)}
	s.threadID.Store("parent")
	w := &asyncSteerWriter{s: s}
	s.stdin = w
	steered, err := s.SteerUserInput("Which database?: SQLite")
	if err != nil || !steered {
		t.Fatalf("SteerUserInput = %v, %v", steered, err)
	}
	if w.request.Method != "turn/steer" || w.request.Params["threadId"] != "parent" || w.request.Params["expectedTurnId"] != "active" {
		t.Fatalf("request = %#v", w.request)
	}
	input := w.request.Params["input"].([]any)[0].(map[string]any)
	if input["text"] != "Which database?: SQLite" {
		t.Fatalf("answer input = %#v", input)
	}
	s.currentTurn = ""
	if steered, err := s.SteerUserInput("late answer"); err != nil || steered {
		t.Fatalf("idle answer = %v, %v; want ordinary Send path", steered, err)
	}
}
