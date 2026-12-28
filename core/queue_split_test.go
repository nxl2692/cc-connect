package core

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type splitCards struct {
	queueChoicePlatform
	ids   []string
	cards []*Card
}

func (p *splitCards) ReplyQueueChoice(_ context.Context, _ any, id string, card *Card) error {
	p.ids = append(p.ids, id)
	p.cards = append(p.cards, card)
	return nil
}

func TestCUJ_A12_QueueSelectedMessageOnly(t *testing.T) {
	for _, action := range []string{"keep", "steer", "split", "disabled"} {
		t.Run(action, func(t *testing.T) {
			p := &splitCards{}
			p.n = "quoted"
			original := &queueChoiceSession{asyncInputSession: asyncInputSession{events: make(chan Event, 16)}, outcome: TurnSteerAccepted}
			fresh := &queueChoiceSession{asyncInputSession: asyncInputSession{events: make(chan Event, 16)}}
			var starts atomic.Int32
			a := &controllableAgent{startSessionFn: func(context.Context, string) (AgentSession, error) {
				if starts.Add(1) == 1 {
					return original, nil
				}
				return fresh, nil
			}}
			e := NewEngine("split", a, []Platform{p}, t.TempDir()+"/sessions.json", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			e.SetBusyMessageMode("ask")
			e.SetBackgroundConfig(true, 1)
			const key = "quoted:chat:alice"
			send := func(id string) {
				m := &Message{SessionKey: key, UserID: "alice", Platform: p.Name(), MessageID: id, Content: id, ReplyCtx: id}
				if id == "C" {
					m.Files = []FileAttachment{{FileName: "a.txt", Data: []byte("body")}}
				}
				e.ReceiveMessage(p, m)
			}
			send("A")
			reviewWait(t, 3*time.Second, "running", func() bool {
				st := e.lookupInteractiveState(key)
				if st == nil {
					return false
				}
				st.mu.Lock()
				defer st.mu.Unlock()
				return st.agentSession != nil && !st.steerStarting && !st.steerAdmissionClosed && original.ActiveTurnID() != ""
			})
			send("B")
			send("C")
			if len(p.cards) != 2 || len(p.cards[1].CollectButtons()[0]) != 3 {
				t.Fatalf("expected two three-button cards, got %v", p.cards)
			}
			if action == "disabled" {
				e.SetBackgroundConfig(false, 0)
			}
			click := func(actionID string) {
				e.ReceiveMessage(p, &Message{SessionKey: key, UserID: "alice", Platform: p.Name(), Content: actionID, QueueChoiceID: p.ids[1], ReplyCtx: "C", QueueCard: &QueueCardUpdate{Deadline: time.Now().Add(4 * time.Second), Replace: func(context.Context, string) error { return nil }}})
			}
			if action == "split" || action == "disabled" {
				click("3")
			} else if action == "steer" {
				click("2")
			} else {
				click("1")
			}
			if action == "split" {
				reviewWait(t, 3*time.Second, "new foreground", func() bool { return fresh.ActiveTurnID() != "" })
				fresh.mu.Lock()
				if len(fresh.sent) != 1 || fresh.sent[0] != "C" {
					t.Errorf("unexpected new foreground input %v", fresh.sent)
				}
				fresh.mu.Unlock()
				if e.sessions.LaneIsForeground(key) {
					t.Error("original lane still foreground")
				}
				fresh.events <- Event{Type: EventResult, Content: "C result", Done: true}
			} else if starts.Load() != 1 {
				t.Error("unexpected rotation")
			}
			original.mu.Lock()
			if action == "steer" && (len(original.steered) != 1 || original.steered[0] != "C" || len(original.steeredFiles) != 1) {
				t.Error("wrong supplement")
			}
			original.mu.Unlock()
			original.events <- Event{Type: EventResult, Content: "A result", Done: true}
			reviewWait(t, 3*time.Second, "B follows A", func() bool { return original.ActiveTurnID() == "turn-2" })
			original.mu.Lock()
			if original.sent[1] != "B" {
				t.Errorf("B lost its position: %v", original.sent)
			}
			original.mu.Unlock()
			click("3")
			original.events <- Event{Type: EventResult, Content: "B result", Done: true}
			if action == "keep" || action == "disabled" {
				reviewWait(t, 3*time.Second, "C follows B", func() bool { return original.ActiveTurnID() == "turn-3" })
				original.events <- Event{Type: EventResult, Content: "C result", Done: true}
			}
			reviewWait(t, 3*time.Second, "completed", func() bool { return !e.sessions.ActiveSession(key).Busy() })
			original.mu.Lock()
			defer original.mu.Unlock()
			if (action == "split" || action == "steer") && len(original.sent) != 2 {
				t.Fatalf("replayed: %v", original.sent)
			}
		})
	}
}
