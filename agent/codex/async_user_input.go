package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func (s *appServerSession) handleAsyncUserInput(item map[string]any) bool {
	if item["delivery"] != "async" {
		return false
	}
	var input []struct {
		Title   string   `json:"title"`
		Options []string `json:"options"`
	}
	raw, err := json.Marshal(item["questions"])
	if err == nil {
		err = json.Unmarshal(raw, &input)
	}
	var questions []core.UserQuestion
	if err == nil {
		for _, in := range input {
			if strings.TrimSpace(in.Title) == "" {
				continue
			}
			q := core.UserQuestion{Question: in.Title}
			for _, option := range in.Options {
				q.Options = append(q.Options, core.UserQuestionOption{Label: option})
			}
			questions = append(questions, q)
		}
	}
	id, _ := item["id"].(string)
	if id != "" && len(questions) > 0 {
		s.emit(core.Event{Type: core.EventUserInputRequest, RequestID: id, Questions: questions})
	} else if text, _ := item["text"].(string); strings.TrimSpace(text) != "" {
		s.emit(core.Event{Type: core.EventText, Content: text})
	}
	return true
}

func (s *appServerSession) SteerUserInput(prompt string) (bool, error) {
	outcome, err := s.SteerTurn(s.ActiveTurnID(), prompt)
	return outcome == core.TurnSteerAccepted, err
}

func (s *appServerSession) ActiveTurnID() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.currentTurn
}

func (s *appServerSession) SteerTurn(expectedTurnID, prompt string) (core.TurnSteerOutcome, error) {
	return s.SteerTurnWithAttachments(expectedTurnID, prompt, "", nil, nil)
}

func (s *appServerSession) SteerTurnWithAttachments(expectedTurnID, prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) (core.TurnSteerOutcome, error) {
	if expectedTurnID == "" || s.ActiveTurnID() != expectedTurnID {
		return core.TurnSteerRejected, nil
	}
	prompt, imagePaths, err := s.stageTurnInput(prompt, messageID, images, files)
	if err != nil {
		return core.TurnSteerRejected, err // no RPC was sent; independent queueing remains safe
	}
	if s.ActiveTurnID() != expectedTurnID {
		return core.TurnSteerRejected, nil
	}
	params := map[string]any{
		"threadId":       s.CurrentSessionID(),
		"expectedTurnId": expectedTurnID,
		"input":          appServerUserInput(prompt, imagePaths),
	}
	var response struct {
		TurnID string `json:"turnId"`
	}
	if err := s.requestWithTimeout("turn/steer", params, &response, 10*time.Second); err != nil {
		outcome := core.TurnSteerUnknown
		var rejected *rpcError
		if errors.As(err, &rejected) && (rejected.Code == -32600 || rejected.Code == -32601 || rejected.Code == -32602) {
			outcome = core.TurnSteerRejected
		}
		return outcome, fmt.Errorf("codex app-server turn/steer: %w", err)
	}
	if response.TurnID != expectedTurnID {
		return core.TurnSteerUnknown, fmt.Errorf("codex app-server steer returned turn %q, want %q", response.TurnID, expectedTurnID)
	}
	return core.TurnSteerAccepted, nil
}

var _ core.UserInputSteerer = (*appServerSession)(nil)
var _ core.ActiveTurnSteerer = (*appServerSession)(nil)
var _ core.AttachmentTurnSteerer = (*appServerSession)(nil)
