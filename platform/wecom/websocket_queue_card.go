package wecom

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	queueKeyPrefix  = "queue:"
	queueTaskPrefix = "ccq_"
)

type wsCardEvent struct {
	EventKey string `json:"event_key"`
	TaskID   string `json:"task_id"`
}

// A click may omit chatid. Keep the original route and the same short,
// redacted summary already shown on the card. Only opaque IDs go in keys.
type wsQueueCard struct {
	newTask  bool
	choiceID string
	summary  string
	reply    wsReplyContext
	expires  time.Time
}

type wsQueueCards struct {
	mu     sync.Mutex
	byTask map[string]wsQueueCard
}

func (c *wsQueueCards) remember(task string, card wsQueueCard) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byTask == nil {
		c.byTask = make(map[string]wsQueueCard)
	}
	now := time.Now()
	for k, v := range c.byTask {
		if now.After(v.expires) {
			delete(c.byTask, k)
		}
	}
	if len(c.byTask) >= 4096 {
		return false // prefer a text prompt over an unroutable card
	}
	card.expires = now.Add(24 * time.Hour)
	c.byTask[task] = card
	return true
}

func (p *WSPlatform) ReplyQueueChoice(ctx context.Context, replyCtx any, choiceID string, card *core.Card) error {
	rc, ok := replyCtx.(wsReplyContext)
	if !ok || rc.state == nil || rc.reqID == "" || rc.chatID == "" || rc.userID == "" || choiceID == "" {
		return errors.New("wecom-ws: missing callback for queue card")
	}
	payload, err := buildWeComTemplateCard(card)
	if err != nil {
		return err
	}
	buttons, ok := payload["button_list"].([]map[string]any)
	if !ok || (len(buttons) != 2 && len(buttons) != 3) {
		return errors.New("wecom-ws: invalid queue card actions")
	}
	taskID, ok := payload["task_id"].(string)
	if !ok || taskID == "" {
		return errors.New("wecom-ws: missing queue card task ID")
	}
	task := queueTaskPrefix + taskID
	payload["task_id"] = task
	for i, button := range buttons {
		action, _ := button["key"].(string)
		if action != fmt.Sprint(i+1) {
			return errors.New("wecom-ws: invalid queue card button")
		}
		button["key"] = queueKeyPrefix + task + ":" + action
	}
	entry := wsQueueCard{newTask: len(buttons) == 3, choiceID: choiceID, reply: rc}
	for _, elem := range card.Elements {
		if summary, ok := elem.(core.CardMarkdown); ok {
			entry.summary = summary.Content
			break
		}
	}
	// Register before writing: a fast click may arrive before the ACK.
	if !p.queueCards.remember(task, entry) {
		return errors.New("wecom-ws: queue card routing table full")
	}
	return p.replyTemplateCard(ctx, rc, payload)
}

func (p *WSPlatform) handleQueueCard(event wsCardEvent, user, chat, msgID, reqID string, seconds int64) {
	// WeCom allows five seconds after the event. Reserve time for transit.
	deadline := time.Now().Add(4500 * time.Millisecond)
	key, ok := strings.CutPrefix(event.EventKey, queueKeyPrefix)
	task, action, found := strings.Cut(key, ":")
	if !ok || !found || (action != "1" && action != "2" && action != "3") || (event.TaskID != "" && event.TaskID != task) {
		return
	}
	if msgID == "" {
		msgID = event.EventKey
	}
	msgID = "queue-event:" + msgID
	// Only the first valid click can consume a card. Check ownership before
	// claiming it, so another member cannot disable the sender's buttons.
	p.queueCards.mu.Lock()
	card, ok := p.queueCards.byTask[task]
	rc := card.reply
	if !ok || (action == "3" && !card.newTask) || time.Now().After(card.expires) || user != rc.userID || (chat != "" && chat != rc.chatID) || p.dedup.IsDuplicate(msgID) {
		p.queueCards.mu.Unlock()
		return
	}
	delete(p.queueCards.byTask, task)
	p.queueCards.mu.Unlock()

	go func() {
		// A rate limit or another engine pre-check may reject the click before
		// it reaches the queue. In that case allow a fresh click on this card.
		handled := false
		update := &core.QueueCardUpdate{Deadline: deadline, Replace: func(ctx context.Context, title string) error {
			return p.replaceQueueCard(ctx, reqID, task, title, card)
		}}
		msg := &core.Message{
			SessionKey: fmt.Sprintf("wecom:%s:%s", rc.chatID, user),
			Platform:   p.Name(), MessageID: msgID, UserID: user, UserName: user,
			ChatID: rc.chatID, ChatName: rc.chatID, ChatType: rc.chatType,
			QueueChoiceID: card.choiceID, QueueCard: update, Content: action, ReplyCtx: rc,
			OnAccepted: func() { handled = true },
		}
		var token *core.InboundAdmission
		var err error
		if p.strictInbound {
			token, err = admitWeComInbound(p, p.strictEngine, rc.chatID, msg.SessionKey, user, msgID, seconds)
		}
		if err == nil {
			dispatchWeComInbound(p, p.strictEngine, p.handler, msg, token, seconds, rc.chatID)
		}
		if !handled {
			p.queueCards.mu.Lock()
			p.queueCards.byTask[task] = card
			p.queueCards.mu.Unlock()
		}
	}()
}

// The update must use the button event's request ID, not the message ID used
// to send the original card. Omitting userids updates the shared card.
func (p *WSPlatform) replaceQueueCard(ctx context.Context, reqID, task, title string, card wsQueueCard) error {
	if reqID == "" || reqID == card.reply.reqID {
		return errors.New("wecom-ws: missing distinct queue card event request ID")
	}
	payload := map[string]any{
		"card_type": "text_notice", "task_id": task,
		"main_title":  map[string]string{"title": title},
		"card_action": map[string]int{"type": 0},
	}
	if card.summary != "" {
		payload["sub_title_text"] = card.summary
	}
	frame := map[string]any{
		"cmd":     "aibot_respond_update_msg",
		"headers": map[string]string{"req_id": reqID},
		"body":    map[string]any{"response_type": "update_template_card", "template_card": payload},
	}
	return p.writeAndWaitAckStrict(ctx, frame, reqID, wsAckTimeout, quotaTarget{recipient: card.reply.chatID})
}
