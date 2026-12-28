package wecom

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestBuildWeComTemplateCard(t *testing.T) {
	card := core.NewCard().
		Title("Permission Request", "red").
		Markdown("Agent requests to run `rm -rf /tmp/test`").
		Buttons(
			core.PrimaryBtn("Allow", "perm:allow"),
			core.DangerBtn("Deny", "perm:deny"),
		).
		Build()

	payload, err := buildWeComTemplateCard(card)
	if err != nil {
		t.Fatalf("buildWeComTemplateCard error: %v", err)
	}

	if payload["card_type"] != "button_interaction" {
		t.Errorf("expected card_type=button_interaction, got %v", payload["card_type"])
	}

	mainTitle, ok := payload["main_title"].(map[string]string)
	if !ok || mainTitle["title"] != "Permission Request" {
		t.Errorf("expected main_title.title='Permission Request', got %v", payload["main_title"])
	}

	subTitle, ok := payload["sub_title_text"].(string)
	if !ok || !strings.Contains(subTitle, "rm -rf /tmp/test") {
		t.Errorf("expected sub_title_text containing markdown, got %v", payload["sub_title_text"])
	}

	buttons, ok := payload["button_list"].([]map[string]any)
	if !ok || len(buttons) != 2 {
		t.Fatalf("expected 2 buttons, got %v", payload["button_list"])
	}

	if buttons[0]["text"] != "Allow" || buttons[0]["key"] != "perm:allow" || buttons[0]["style"] != 1 {
		t.Errorf("button 0 mismatch: %+v", buttons[0])
	}
	if buttons[1]["text"] != "Deny" || buttons[1]["key"] != "perm:deny" || buttons[1]["style"] != 3 {
		t.Errorf("button 1 mismatch: %+v", buttons[1])
	}
}

func TestBuildWeComTemplateCard_TextNotice(t *testing.T) {
	card := core.NewCard().
		Title("Notice", "blue").
		Markdown("Simple text notice without buttons").
		Build()

	payload, err := buildWeComTemplateCard(card)
	if err != nil {
		t.Fatalf("buildWeComTemplateCard error: %v", err)
	}

	if payload["card_type"] != "text_notice" {
		t.Errorf("expected card_type=text_notice, got %v", payload["card_type"])
	}
}

func TestParseWeComCardAction(t *testing.T) {
	tests := []struct {
		key      string
		wantText string
		wantPerm bool
	}{
		{"perm:allow", "allow", true},
		{"perm:deny", "deny", true},
		{"perm:allow_all", "allow all", true},
		{"perm:deny_all", "deny all", true},
		{"cmd:/foreground 3", "/foreground 3", false},
		{"cmd:/background show 3", "/background show 3", false},
		{"cmd:/background history 2", "/background history 2", false},
		{"cmd:allow", "cmd:allow", false},
		{"askq:s.id:0:1", "askq:s.id:0:1", false},
		{"act:/stop", "act:/stop", false},
		{"custom_key", "custom_key", false},
	}

	for _, tt := range tests {
		gotText, gotPerm := parseWeComCardAction(tt.key)
		if gotText != tt.wantText || gotPerm != tt.wantPerm {
			t.Errorf("parseWeComCardAction(%q) = (%q, %v), want (%q, %v)",
				tt.key, gotText, gotPerm, tt.wantText, tt.wantPerm)
		}
	}
}

func TestWSEventCallback_BackgroundCardRoutesAsClickerCommand(t *testing.T) {
	p, captured := newCapturedWSPlatform()
	p.allowFrom = "alice"
	p.handleEventCallback(wsFrame{Body: json.RawMessage(`{
		"msgid":"action-3", "chatid":"room", "from":{"userid":"alice"},
		"event":{"eventtype":"template_card_event","event_key":"cmd:/background show 3"}
	}`)})
	select {
	case msg := <-captured:
		if msg.Content != "/background show 3" || msg.IsPermissionResponse ||
			msg.SessionKey != "wecom:room:alice" || msg.UserID != "alice" || msg.MessageID != "action-3" {
			t.Fatalf("unexpected background card command: %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no card action dispatched")
	}
}

func TestWSEventCallback_TemplateCardEvent(t *testing.T) {
	var handledMsg *core.Message
	var wg sync.WaitGroup
	wg.Add(1)

	p := &WSPlatform{
		botID: "bot_123",
		handler: func(platform core.Platform, msg *core.Message) {
			handledMsg = msg
			wg.Done()
		},
	}

	eventJSON := `{
		"msgid": "msg_event_1",
		"create_time": 1700000000,
		"aibotid": "bot_123",
		"chatid": "chat_456",
		"from": {"userid": "user_789"},
		"msgtype": "event",
		"event": {
			"eventtype": "template_card_event",
			"event_key": "perm:allow",
			"task_id": "task_abc"
		}
	}`

	frame := wsFrame{
		Cmd:     "aibot_event_callback",
		Headers: wsFrameHeaders{ReqID: "req_evt_1"},
		Body:    json.RawMessage(eventJSON),
	}

	p.handleEventCallback(frame)

	if waitTimeout(&wg, 2*time.Second) {
		t.Fatal("timed out waiting for event callback handler")
	}

	if handledMsg == nil {
		t.Fatal("expected handledMsg to be set")
	}

	if handledMsg.UserID != "user_789" {
		t.Errorf("UserID = %q, want user_789", handledMsg.UserID)
	}
	if handledMsg.Content != "allow" {
		t.Errorf("Content = %q, want allow", handledMsg.Content)
	}
	if !handledMsg.IsPermissionResponse {
		t.Errorf("IsPermissionResponse = false, want true")
	}
}

func waitTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	c := make(chan struct{})
	go func() {
		defer close(c)
		wg.Wait()
	}()
	select {
	case <-c:
		return false // completed
	case <-time.After(timeout):
		return true // timed out
	}
}

// Regression test for #2277: WeCom requires template_card.task_id on
// card_type=button_interaction and rejects the message without it. On the
// WebSocket ReplyCard path the frame is fire-and-forget, so the missing field
// made permission prompts disappear without an error.
func TestBuildWeComTemplateCard_ButtonCardHasTaskID(t *testing.T) {
	card := core.NewCard().
		Title("Permission Request", "red").
		Markdown("Agent requests to run a command").
		Buttons(
			core.PrimaryBtn("Allow", "perm:allow"),
			core.DangerBtn("Deny", "perm:deny"),
		).
		Build()

	validID := regexp.MustCompile(`^[A-Za-z0-9_@-]+$`)
	seen := make(map[string]bool)
	for i := 0; i < 2; i++ {
		payload, err := buildWeComTemplateCard(card)
		if err != nil {
			t.Fatalf("buildWeComTemplateCard error: %v", err)
		}
		if payload["card_type"] != "button_interaction" {
			t.Fatalf("expected button_interaction, got %v", payload["card_type"])
		}
		taskID, _ := payload["task_id"].(string)
		if taskID == "" {
			t.Fatal("button_interaction card has no task_id")
		}
		if len(taskID) > 128 {
			t.Errorf("task_id %q exceeds 128 bytes", taskID)
		}
		if !validID.MatchString(taskID) {
			t.Errorf("task_id %q contains characters WeCom rejects", taskID)
		}
		if seen[taskID] {
			t.Errorf("task_id %q reused across cards", taskID)
		}
		seen[taskID] = true
	}

	// task_id is only mandatory for button cards; text_notice keeps the payload
	// minimal.
	textCard := core.NewCard().Title("Notice", "blue").Markdown("hello").Build()
	textPayload, err := buildWeComTemplateCard(textCard)
	if err != nil {
		t.Fatalf("buildWeComTemplateCard error: %v", err)
	}
	if _, ok := textPayload["task_id"]; ok {
		t.Errorf("text_notice card should not carry task_id, got %v", textPayload["task_id"])
	}
}

// WeCom also requires main_title for button_interaction; a header-less card must
// still be deliverable rather than silently rejected.
func TestBuildWeComTemplateCard_ButtonCardWithoutHeaderGetsTitle(t *testing.T) {
	card := core.NewCard().
		Markdown("Agent requests to run a command").
		Buttons(core.PrimaryBtn("Allow", "perm:allow")).
		Build()

	payload, err := buildWeComTemplateCard(card)
	if err != nil {
		t.Fatalf("buildWeComTemplateCard error: %v", err)
	}
	if payload["card_type"] != "button_interaction" {
		t.Fatalf("expected button_interaction, got %v", payload["card_type"])
	}
	mainTitle, ok := payload["main_title"].(map[string]string)
	if !ok || strings.TrimSpace(mainTitle["title"]) == "" {
		t.Fatalf("button card without header must still carry main_title, got %v", payload["main_title"])
	}
}

func TestWSQueueCard_BindsClickToSenderAndChat(t *testing.T) {
	f := newWSQuotaFixture(t, quotaOptions(10, 100))
	p := f.p
	p.allowFrom = "*"
	messages := make(chan *core.Message, 8)
	p.handler = func(_ core.Platform, msg *core.Message) {
		if msg.OnAccepted != nil {
			msg.OnAccepted()
		}
		if msg.QueueCard != nil {
			if err := msg.QueueCard.Replace(t.Context(), "Added"); err != nil {
				t.Error(err)
			}
		}
		messages <- msg
	}
	rc := wsReplyContext{reqID: "callback", chatID: "team", userID: "alice", chatType: "group", state: &wsReplyState{}}
	card := core.NewCard().Title("Busy", "blue").Markdown("my request").Note("Choose").Buttons(core.DefaultBtn("Keep", "1"), core.PrimaryBtn("Supplement", "2")).Build()
	if err := p.ReplyQueueChoice(context.Background(), rc, "ABCDEFGHIJ", card); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	frame := f.frames[0]
	f.mu.Unlock()
	var body struct {
		Card struct {
			Task    string `json:"task_id"`
			Buttons []struct {
				Key string `json:"key"`
			} `json:"button_list"`
		} `json:"template_card"`
	}
	if err := json.Unmarshal(frame.Body, &body); err != nil || frame.Cmd != "aibot_respond_msg" || frame.Headers.ReqID != rc.reqID || body.Card.Task == "" || len(body.Card.Buttons) != 2 {
		t.Fatalf("unexpected queue card: %s, %v", frame.Body, err)
	}
	click := func(msgID, user, chat, task, key string, nested bool) {
		event := map[string]any{"event_key": key, "task_id": task}
		if nested {
			event = map[string]any{"template_card_event": event}
		}
		event["eventtype"] = "template_card_event"
		raw, err := json.Marshal(map[string]any{"msgid": msgID, "from": map[string]string{"userid": user}, "chatid": chat, "event": event})
		if err != nil {
			t.Fatal(err)
		}
		p.handleFrame(wsFrame{Cmd: "aibot_event_callback", Headers: wsFrameHeaders{ReqID: "event-" + msgID}, Body: raw})
	}
	task, keep, steer := body.Card.Task, body.Card.Buttons[0].Key, body.Card.Buttons[1].Key
	click("unoffered", "alice", "team", task, queueKeyPrefix+task+":3", false)
	click("wrong-user", "bob", "team", task, steer, false)
	click("wrong-chat", "alice", "other", task, steer, false)
	click("wrong-task", "alice", "team", task+"x", steer, false)
	click("invalid", "alice", "team", task, "perm:allow", false)
	click("first", "alice", "", task, steer, true)
	click("first", "alice", "", task, steer, true)
	click("second", "alice", "team", task, keep, false)
	select {
	case msg := <-messages:
		if msg.SessionKey != "wecom:team:alice" || msg.UserID != "alice" || msg.QueueChoiceID != "ABCDEFGHIJ" || msg.Content != "2" || msg.IsPermissionResponse || msg.ReplyCtx != rc || msg.MessageID != "queue-event:first" {
			t.Fatalf("unexpected click: %+v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("missing click")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.frames) != 2 {
		t.Fatalf("want exactly a prompt and an update, got %d frames", len(f.frames))
	}
	update := f.frames[1]
	var result struct {
		ResponseType string         `json:"response_type"`
		Card         map[string]any `json:"template_card"`
	}
	if err := json.Unmarshal(update.Body, &result); err != nil {
		t.Fatal(err)
	}
	if update.Cmd != "aibot_respond_update_msg" || update.Headers.ReqID != "event-first" ||
		result.ResponseType != "update_template_card" || result.Card["task_id"] != task ||
		result.Card["card_type"] != "text_notice" || result.Card["button_list"] != nil ||
		result.Card["sub_title_text"] != "my request" || !strings.Contains(string(update.Body), "Added") {
		t.Fatalf("incorrect in-place update: %s, %s", update.Headers.ReqID, update.Body)
	}
}

func TestWSQueueCard_NewTaskCallback(t *testing.T) {
	f := newWSQuotaFixture(t, quotaOptions(10, 100))
	p := f.p
	p.allowFrom = "*"
	events := make(chan *core.Message, 1)
	p.handler = func(_ core.Platform, m *core.Message) { m.OnAccepted(); events <- m }
	rc := wsReplyContext{reqID: "request", chatID: "room", userID: "alice", chatType: "group", state: &wsReplyState{}}
	card := core.NewCard().Title("Busy", "blue").Buttons(core.DefaultBtn("Keep", "1"), core.PrimaryBtn("Supplement", "2"), core.DefaultBtn("New", "3")).Build()
	if err := p.ReplyQueueChoice(t.Context(), rc, "ABCDEFGHIJ", card); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	raw := f.frames[0].Body
	f.mu.Unlock()
	var body struct {
		Card struct {
			Task    string `json:"task_id"`
			Buttons []struct {
				Key string `json:"key"`
			} `json:"button_list"`
		} `json:"template_card"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || len(body.Card.Buttons) != 3 {
		t.Fatalf("invalid task card: %s", raw)
	}
	p.handleQueueCard(wsCardEvent{EventKey: body.Card.Buttons[2].Key, TaskID: body.Card.Task}, "alice", "room", "event", "event-request", time.Now().Unix())
	select {
	case m := <-events:
		if m.Content != "3" || m.QueueChoiceID != "ABCDEFGHIJ" || m.SessionKey != "wecom:room:alice" {
			t.Fatal("wrong task callback")
		}
	case <-time.After(time.Second):
		t.Fatal("missing new task callback")
	}
}
