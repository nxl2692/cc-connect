package core

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestParseQueueChoiceReply_DynamicDisplayMentions(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"1", "1"},
		{"2", "2"},
		{"@Frank.Niu-牛浠龙的机器人 1", "1"},
		{"@值班机器人 1（保持排队）", "1"},
		{"＠另一个昵称\u00a02（补充引导）", "2"},
		{"@Bot\n2 (Supplement)", "2"},
		{"1 (Mantener en cola)", "1"},
		{"2（実行中のタスクに補足）", "2"},
		{"@Bot", ""},
		{"@Bot 12", ""},
		{"@Bot 请不要选 2", ""},
		{"通知 @同事 1", ""},
		{"@Bot 2 开始其他任务", ""},
		{"1（补充引导）", ""},
		{"2（保持排队）", ""},
	} {
		if got := parseQueueChoiceReply(tc.text); got != tc.want {
			t.Errorf("parseQueueChoiceReply(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

type queueChoicePlatform struct{ quotedQuestionPlatform }

func (*queueChoicePlatform) SupportsQuotedMessageChoices(any) bool { return true }

// TurnSteerOutcome distinguishes a definite rejection from uncertain delivery.
// Only a definite rejection is safe to retry as an independent queued request.
type TurnSteerOutcome int

const (
	TurnSteerRejected TurnSteerOutcome = iota
	TurnSteerAccepted
	TurnSteerUnknown
)

type queueChoiceSession struct {
	asyncInputSession
	outcome       TurnSteerOutcome
	entered       chan struct{}
	release       chan struct{}
	sendStarted   chan struct{}
	startTurn     chan struct{}
	steeredFiles  []FileAttachment
	steeredImages []ImageAttachment
}

func (s *queueChoiceSession) SendPinnedSteer(_ context.Context, turn, prompt, id string, images []ImageAttachment, files []FileAttachment) (SteerResult, error) {
	outcome, err := s.SteerTurn(turn, prompt)
	if outcome == TurnSteerAccepted {
		s.mu.Lock()
		s.steeredFiles = append(s.steeredFiles, files...)
		s.steeredImages = append(s.steeredImages, images...)
		s.mu.Unlock()
	}
	if outcome == TurnSteerRejected {
		return SteerResult{}, &SteerNotAcceptedError{Err: fmt.Errorf("turn rejected")}
	}
	if outcome == TurnSteerUnknown {
		return SteerResult{Disposition: SteerUnconfirmed}, err
	}
	return SteerResult{Disposition: SteerQueued}, nil
}

func (s *queueChoiceSession) Send(prompt, id string, images []ImageAttachment, files []FileAttachment) error {
	if s.startTurn != nil {
		s.mu.Lock()
		first := len(s.sent) == 0
		s.mu.Unlock()
		if first {
			close(s.sendStarted)
			<-s.startTurn
		}
	}
	return s.asyncInputSession.Send(prompt, id, images, files)
}

func (s *queueChoiceSession) ActiveTurnID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active {
		return ""
	}
	return fmt.Sprintf("turn-%d", len(s.sent))
}

func (s *queueChoiceSession) SteerTurn(expected, prompt string) (TurnSteerOutcome, error) {
	if s.entered != nil {
		s.entered <- struct{}{}
		<-s.release
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || expected != fmt.Sprintf("turn-%d", len(s.sent)) {
		return TurnSteerRejected, nil
	}
	if s.outcome == TurnSteerAccepted {
		s.steered = append(s.steered, prompt)
		return s.outcome, nil
	}
	return s.outcome, fmt.Errorf("simulated steering delivery failure")
}

func TestQueueChoice_StartupTransferPreservesUnsentSteering(t *testing.T) {
	for _, transmitted := range []bool{false, true} {
		t.Run(fmt.Sprint("transmitted=", transmitted), func(t *testing.T) {
			e := NewEngine("test", &stubAgent{}, nil, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			session := e.sessions.GetOrCreateActive("key")
			gen, _ := session.TryLock()
			defer session.Unlock(gen)
			old := &interactiveState{busySession: session}
			c := &queueChoice{id: "ABCDEFGHIJ", targetTaskID: ensureQueueTaskIdentityLocked(old), status: queueChoiceSending, deliveryStarted: transmitted}
			old.queueChoices = map[string]*queueChoice{c.id: c}
			old.queueChoiceOrder = []string{c.id}
			old.pendingMessages = []queuedMessage{{choice: c, content: "supplement"}}
			backend := &queueChoiceSession{asyncInputSession: asyncInputSession{active: true, sent: []string{"original task"}, events: make(chan Event, 2)}, outcome: TurnSteerAccepted}
			next := &interactiveState{busySession: session, agentSession: backend}
			e.interactiveMu.Lock()
			adoptPendingFromPlaceholder(old, next)
			e.interactiveStates["key"] = next
			e.interactiveMu.Unlock()
			state, choice, steerer, turn := e.awaitOriginalQueueTurn("key", old, c)
			if transmitted {
				if steerer != nil || next.pendingMessages[0].choice.status != queueChoiceUnknown {
					t.Fatal("in-flight input was automatically retried after replacement")
				}
				return
			}
			if state != next || choice == c || steerer == nil || turn != "turn-1" {
				t.Fatal("unsent startup choice did not follow its original task")
			}
			if outcome, err := steerer.SendPinnedSteer(t.Context(), turn, "supplement", "", nil, nil); outcome.Disposition != SteerQueued || err != nil {
				t.Fatalf("startup steering = %v, %v", outcome, err)
			}
		})
	}
}

func TestQueueCard_SlowSteerAndUpdateFallback(t *testing.T) {
	p := &queueChoicePlatform{}
	p.n = "quoted"
	e := NewEngine("queue-card", &stubAgent{}, []Platform{p}, t.TempDir()+"/sessions.json", LangChinese)
	t.Cleanup(func() { _ = e.Stop() })
	updates := make(chan string, 2)
	msg := &Message{QueueChoiceID: "ABCDEFGHIJ", QueueCard: &QueueCardUpdate{
		Deadline: time.Now().Add(time.Second),
		Replace:  func(_ context.Context, title string) error { updates <- title; return nil },
	}}
	finish := e.queueSteerFeedback(p, msg, msg.QueueChoiceID, true)
	select {
	case got := <-updates:
		if got != e.i18n.T(MsgQueueCardSelected) {
			t.Fatalf("premature result: %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("missed event window")
	}
	finish(MsgQueueChoiceSteered)
	if len(updates) != 0 || len(p.getSent()) != 0 {
		t.Fatal("slow success must not confirm a second time")
	}
	msg.QueueCard.Deadline = time.Now().Add(5 * time.Second)
	msg.QueueCard.Replace = func(context.Context, string) error { return fmt.Errorf("update rejected") }
	e.queueSteerFeedback(p, msg, msg.QueueChoiceID, true)(MsgQueueChoiceSteered)
	if got := p.getSent(); len(got) != 1 || got[0] != e.i18n.T(MsgQueueChoiceSteered) {
		t.Fatalf("want one final fallback, got %v", got)
	}
}
