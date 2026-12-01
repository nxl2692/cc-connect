package core

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"
)

type queueChoiceState string

const (
	queueChoicePending queueChoiceState = "choice_pending"
	queueChoiceQueued  queueChoiceState = "queued"
	queueChoiceSending queueChoiceState = "steering"
	queueChoiceUnknown queueChoiceState = "delivery_unknown"
	queueChoiceSteered queueChoiceState = "steered"
	queueChoiceStarted queueChoiceState = "started"
	queueChoiceExpired queueChoiceState = "expired"
)

// All fields are protected by the owning interactiveState.mu. Choices remain
// briefly after dequeue so late or repeated replies cannot become new requests.
type queueChoice struct {
	id              string
	userID          string
	platform        string
	targetTaskID    string
	targetTurnID    string
	progressTurn    uint64
	status          queueChoiceState
	allowLate       bool // a reserved request can resume after newer work has run
	deliveryStarted bool
}

// The engine task exists before the backend exposes a turn ID. Generation
// distinguishes fresh foreground requests; each dequeue assigns a new task ID
// even though a queue drain keeps the same session lock generation.
func ensureQueueTaskIdentityLocked(state *interactiveState) string {
	var generation uint64
	if state.busySession != nil {
		state.busySession.mu.Lock()
		generation = state.busySession.lockGen
		state.busySession.mu.Unlock()
	}
	if state.currentTaskID == "" || state.currentTaskGeneration != generation {
		state.currentTaskID = newQuestionQuoteID()
		state.currentTaskGeneration = generation
	}
	return state.currentTaskID
}

// A replaced state has a different mutex. Copy its receipts and rebind pending
// entries instead of sharing mutable choices with an RPC still finishing on the
// old state. In-flight delivery must stay held until explicitly resolved.
func adoptQueueChoicesLocked(existing, next *interactiveState) {
	if len(existing.queueChoices) == 0 {
		return
	}
	next.queueChoices = make(map[string]*queueChoice, len(existing.queueChoices))
	next.queueChoiceOrder = append([]string(nil), existing.queueChoiceOrder...)
	for id, previous := range existing.queueChoices {
		copy := *previous
		if copy.status == queueChoiceSending && copy.deliveryStarted {
			copy.status = queueChoiceUnknown
		}
		next.queueChoices[id] = &copy
		previous.status = queueChoiceExpired
	}
	for i := range next.pendingMessages {
		if c := next.pendingMessages[i].choice; c != nil {
			next.pendingMessages[i].choice = next.queueChoices[c.id]
		}
	}
	existing.queueChoices, existing.queueChoiceOrder = nil, nil
}

func queueChoiceMessage(id, text string) string {
	return "⏳ [QUEUE-" + id + "]\n" + text
}

func quotedQueueChoiceID(quoted string) string {
	fields := strings.Fields(quoted)
	if len(fields) < 2 || fields[0] != "⏳" {
		return ""
	}
	id := strings.TrimSuffix(strings.TrimPrefix(fields[1], "[QUEUE-"), "]")
	if len(id) != 10 || fields[1] != "[QUEUE-"+id+"]" {
		return ""
	}
	for _, r := range id {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return ""
		}
	}
	return id
}

// Called with state.mu held. Attachment support is advertised by the backend,
// or by its provider while the backend session is still starting.
func (e *Engine) offerQueueChoiceLocked(state *interactiveState, p Platform, msg *Message, q *queuedMessage) {
	quotes, ok := p.(QuotedMessageChoices)
	if !ok || !quotes.SupportsQuotedMessageChoices(msg.ReplyCtx) {
		return
	}
	if len(q.images) != 0 || len(q.files) != 0 {
		if _, supported := state.agentSession.(AttachmentTurnSteerer); !supported {
			provider, supported := state.agent.(AttachmentSteeringProvider)
			if !supported || !provider.SupportsAttachmentSteering() {
				return
			}
		}
	}
	steerer, ok := state.agentSession.(ActiveTurnSteerer)
	if !ok {
		provider, supported := state.agent.(TurnSteeringProvider)
		if !supported || !provider.SupportsTurnSteering() {
			return
		}
	}
	turnID := ""
	if ok {
		turnID = steerer.ActiveTurnID()
	}
	if state.queueChoices == nil {
		state.queueChoices = make(map[string]*queueChoice)
	}
	// Keep at most 64 receipts, plus any still-pending queue entries.
	for _, id := range state.queueChoiceOrder {
		if len(state.queueChoices) < 64 {
			break
		}
		c := state.queueChoices[id]
		if c != nil && (c.status == queueChoiceStarted || c.status == queueChoiceSteered || c.status == queueChoiceExpired) {
			delete(state.queueChoices, id)
		}
	}
	order := state.queueChoiceOrder[:0]
	for _, id := range state.queueChoiceOrder {
		if state.queueChoices[id] != nil {
			order = append(order, id)
		}
	}
	c := &queueChoice{id: newQuestionQuoteID(), userID: msg.UserID, platform: msg.Platform, targetTaskID: ensureQueueTaskIdentityLocked(state), targetTurnID: turnID, status: queueChoicePending}
	if state.busySession != nil {
		e.progress.mu.Lock()
		if run := e.progress.runs[state.busySession]; run != nil {
			c.progressTurn = run.view.Turn
		}
		e.progress.mu.Unlock()
	}
	state.queueChoiceOrder = append(order, c.id)
	state.queueChoices[c.id] = c
	q.choice = c
}

// Queue choices are handled before AI questions and permissions. Only explicit
// quotes are consumed; a bare "1" or "2" remains an ordinary user message.
func (e *Engine) handleQueueChoice(p Platform, msg *Message, content, key string, sessions *SessionManager) bool {
	id := quotedQueueChoiceID(msg.QuotedContent)
	if id == "" {
		return false
	}
	reply := func(k MsgKey) { e.reply(p, msg.ReplyCtx, queueChoiceMessage(id, e.i18n.T(k))) }
	e.interactiveMu.Lock()
	state := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if state == nil {
		reply(MsgQueueChoiceExpired)
		return true
	}
	state.mu.Lock()
	c := state.queueChoices[id]
	if c == nil || state.stopped {
		state.mu.Unlock()
		reply(MsgQueueChoiceExpired)
		return true
	}
	content = parseQueueChoiceReply(content)
	if k := validateQueueChoice(c, msg, content); k != "" {
		state.mu.Unlock()
		reply(k)
		return true
	}
	var q queuedMessage
	found := false
	for _, pending := range state.pendingMessages {
		if pending.choice == c {
			q, found = pending, true
			break
		}
	}
	if !found {
		c.status = queueChoiceExpired
		state.mu.Unlock()
		reply(MsgQueueChoiceExpired)
		return true
	}
	if content == "1" {
		// Explicitly keeping the queue also releases an uncertain delivery,
		// after the user has been told that retrying may duplicate the input.
		c.status = queueChoiceQueued
		state.mu.Unlock()
		reply(MsgQueueChoiceKeep)
		e.wakeQueueAfterChoice(state, key, q.msgSessionKey, sessions)
		return true
	}
	e.steerQueuedChoice(p, msg, state, c, q, key, sessions)
	return true
}

// Called only after an explicit queue prompt was matched. A display mention
// ends at whitespace; never strip the rest of an ordinary user message.
func parseQueueChoiceReply(content string) string {
	text := strings.TrimSpace(content)
	for strings.HasPrefix(text, "@") || strings.HasPrefix(text, "＠") {
		end := strings.IndexFunc(text, unicode.IsSpace)
		if end < 0 || text[:end] == "@" || text[:end] == "＠" {
			return ""
		}
		text = strings.TrimSpace(text[end:])
	}
	if text == "1" || text == "2" {
		return text
	}
	if len(text) < 2 || (text[0] != '1' && text[0] != '2') {
		return ""
	}
	label := strings.TrimSpace(text[1:])
	if strings.HasPrefix(label, "（") && strings.HasSuffix(label, "）") {
		label = strings.TrimSuffix(strings.TrimPrefix(label, "（"), "）")
	} else if strings.HasPrefix(label, "(") && strings.HasSuffix(label, ")") {
		label = strings.TrimSuffix(strings.TrimPrefix(label, "("), ")")
	} else {
		return ""
	}
	label = strings.ToLower(strings.TrimSpace(label))
	switch text[0] {
	case '1':
		switch label {
		case "保持排队", "加入排队", "排队", "保持排隊", "加入排隊", "排隊", "keep queued", "queue", "mantener en cola", "待機を継続":
			return "1"
		}
	case '2':
		switch label {
		case "补充引导", "补充说明", "補充引導", "補充說明", "steer", "supplement", "supplement the current task", "complementar la tarea actual", "実行中のタスクに補足":
			return "2"
		}
	}
	return ""
}

func validateQueueChoice(c *queueChoice, msg *Message, content string) MsgKey {
	if c.userID != msg.UserID || c.platform != msg.Platform {
		return MsgQueueChoiceOwner
	}
	if k := queueChoiceTerminalMessage(c.status); k != "" {
		return k
	}
	if len(msg.Images) != 0 || len(msg.Files) != 0 || (content != "1" && content != "2") {
		return MsgQueueChoiceInvalid
	}
	return ""
}

// The caller holds state.mu; this method releases it before any network I/O.
func (e *Engine) steerQueuedChoice(p Platform, msg *Message, state *interactiveState, c *queueChoice, q queuedMessage, key string, sessions *SessionManager) {
	reply := func(k MsgKey) { e.reply(p, msg.ReplyCtx, queueChoiceMessage(c.id, e.i18n.T(k))) }
	if c.status == queueChoiceUnknown {
		state.mu.Unlock()
		reply(MsgQueueChoiceUnknown)
		return
	}
	if ensureQueueTaskIdentityLocked(state) != c.targetTaskID {
		c.status = queueChoiceQueued
		state.mu.Unlock()
		reply(MsgQueueChoiceEnded)
		e.wakeQueueAfterChoice(state, key, q.msgSessionKey, sessions)
		return
	}
	// Reserve in place before making the RPC. Every dequeue path skips reserved
	// entries, so neither completion nor a second choice can submit it twice.
	c.status = queueChoiceSending
	c.allowLate = true
	session := state.busySession
	starting := c.targetTurnID == ""
	state.mu.Unlock()
	if starting {
		reply(MsgQueueChoiceSending)
	}
	prompt := e.buildSenderPrompt(q.content, q.userID, q.userName, q.msgPlatform, q.msgSessionKey, q.channelKey)
	outcome := TurnSteerRejected
	var err error
	state, c, steerer, turnID := e.awaitOriginalQueueTurn(key, state, c)
	state.mu.Lock()
	session = state.busySession
	state.mu.Unlock()
	if steerer != nil {
		if len(q.images) != 0 || len(q.files) != 0 {
			if sender, ok := steerer.(AttachmentTurnSteerer); ok {
				outcome, err = sender.SteerTurnWithAttachments(turnID, prompt, q.messageID, q.images, q.files)
			}
		} else {
			outcome, err = steerer.SteerTurn(turnID, prompt)
		}
	}
	if err != nil {
		slog.Warn("queued message steering failed", "session", q.msgSessionKey, "outcome", outcome, "error", err)
	}
	state.mu.Lock()
	// A concurrent recall or /stop owns the cancellation; never revive it.
	if c.status != queueChoiceSending || state.stopped {
		state.mu.Unlock()
		reply(MsgQueueChoiceExpired)
		return
	}
	k := MsgQueueChoiceRejected
	switch outcome {
	case TurnSteerAccepted:
		for i := range state.pendingMessages {
			if state.pendingMessages[i].choice == c {
				state.pendingMessages = slices.Delete(state.pendingMessages, i, i+1)
				break
			}
		}
		c.status, k = queueChoiceSteered, MsgQueueChoiceSteered
	case TurnSteerRejected:
		c.status = queueChoiceQueued
	default:
		c.status, k = queueChoiceUnknown, MsgQueueChoiceUnknown
	}
	state.mu.Unlock()
	if outcome == TurnSteerAccepted && session != nil {
		session.AddHistory("user", q.content)
		session.TouchUserActivity()
		sessions.Save()
		e.progress.noteSupplement(session, c.progressTurn, requestSummary(q.content, q.images, q.files), time.Now())
	}
	reply(k)
	e.wakeQueueAfterChoice(state, key, q.msgSessionKey, sessions)
}

func (e *Engine) awaitOriginalQueueTurn(key string, state *interactiveState, c *queueChoice) (*interactiveState, *queueChoice, ActiveTurnSteerer, string) {
	timer := time.NewTimer(15 * time.Second)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer timer.Stop()
	defer ticker.Stop()
	for {
		// Startup replaces a placeholder under interactiveMu. Follow only an
		// unsent choice for the same engine task; an RPC already in flight is
		// deliberately retained as uncertain on the replacement state.
		e.interactiveMu.Lock()
		live := e.interactiveStates[key]
		e.interactiveMu.Unlock()
		if live != nil && live != state {
			live.mu.Lock()
			next := live.queueChoices[c.id]
			valid := next != nil && next.targetTaskID == c.targetTaskID && next.status == queueChoiceSending && !next.deliveryStarted
			live.mu.Unlock()
			if !valid {
				return state, c, nil, ""
			}
			state, c = live, next
		}
		state.mu.Lock()
		valid := !state.stopped && c.status == queueChoiceSending && ensureQueueTaskIdentityLocked(state) == c.targetTaskID
		if !valid || (state.busySession != nil && !state.busySession.Busy()) {
			state.mu.Unlock()
			return state, c, nil, ""
		}
		steerer, ok := state.agentSession.(ActiveTurnSteerer)
		if ok {
			turnID := steerer.ActiveTurnID()
			if c.targetTurnID != "" && turnID != c.targetTurnID {
				state.mu.Unlock()
				return state, c, nil, ""
			}
			if turnID != "" {
				c.targetTurnID = turnID
				c.deliveryStarted = true
				e.progress.mu.Lock()
				if run := e.progress.runs[state.busySession]; run != nil {
					c.progressTurn = run.view.Turn
				}
				e.progress.mu.Unlock()
				state.mu.Unlock()
				return state, c, steerer, turnID
			}
		}
		state.mu.Unlock()
		select {
		case <-e.ctx.Done():
			return state, c, nil, ""
		case <-timer.C:
			return state, c, nil, ""
		case <-ticker.C:
		}
	}
}

func queueChoiceTerminalMessage(status queueChoiceState) MsgKey {
	switch status {
	case queueChoiceSending:
		return MsgQueueChoiceSending
	case queueChoiceSteered:
		return MsgQueueChoiceSteered
	case queueChoiceStarted:
		return MsgQueueChoiceStarted
	case queueChoiceExpired:
		return MsgQueueChoiceExpired
	}
	return ""
}

// Called with state.mu held by every queue drain. Held entries do not block
// unrelated ready work; uncertain input is never silently resubmitted.
func (e *Engine) popReadyQueuedMessageLocked(state *interactiveState) (queuedMessage, bool) {
	for i := 0; i < len(state.pendingMessages); {
		q := state.pendingMessages[i]
		if q.choice != nil && (q.choice.status == queueChoiceSending || q.choice.status == queueChoiceUnknown) {
			i++
			continue
		}
		state.pendingMessages = slices.Delete(state.pendingMessages, i, i+1)
		if (q.choice == nil || !q.choice.allowLate) && e.isQueuedUserMessageStaleForDrainLocked(state, q.userMessageTimeMs) {
			if q.choice != nil {
				q.choice.status = queueChoiceExpired
			}
			continue
		}
		if q.choice != nil {
			q.choice.status = queueChoiceStarted
		}
		ensureQueueTaskIdentityLocked(state)
		state.currentTaskID = newQuestionQuoteID()
		return q, true
	}
	return queuedMessage{}, false
}

func (e *Engine) wakeQueueAfterChoice(state *interactiveState, key, sessionKey string, sessions *SessionManager) {
	e.interactiveMu.Lock()
	current := e.interactiveStates[key] == state
	e.interactiveMu.Unlock()
	state.mu.Lock()
	session, agent, workspace := state.busySession, state.agent, state.workspaceDir
	stopped := state.stopped
	ready := false
	for _, q := range state.pendingMessages {
		if status := queueEntryStatus(q); status != queueChoiceSending && status != queueChoiceUnknown {
			ready = true
			break
		}
	}
	state.mu.Unlock()
	if !current || stopped || !ready || session == nil || sessions.GetOrCreateActive(sessionKey) != session {
		return
	}
	if gen, ok := session.TryLock(); ok {
		go e.drainOrphanedQueue(session, sessions, key, agent, workspace, gen)
	}
}

func queueEntryStatus(q queuedMessage) queueChoiceState {
	if q.choice == nil {
		return queueChoiceQueued
	}
	return q.choice.status
}

func queueEntryStatusKey(status queueChoiceState) MsgKey {
	switch status {
	case queueChoicePending:
		return MsgQueueStatePending
	case queueChoiceSending:
		return MsgQueueStateSending
	case queueChoiceUnknown:
		return MsgQueueStateUnknown
	default:
		return MsgQueueStateQueued
	}
}

func (e *Engine) taskStatusText(sessionKey string, session *Session) string {
	key := e.interactiveKeyForSessionKey(sessionKey)
	var queued []ProgressQueuedRequest
	for _, q := range e.progressQueue("", "") {
		if q.QueueKey == key {
			queued = append(queued, q)
		}
	}
	processing := 0
	if session.Busy() {
		processing = 1
	}
	text := e.i18n.Tf(MsgTaskStatusSummary, processing, len(queued))
	if processing != 0 {
		for _, run := range e.progress.snapshot() {
			if run.session == session && !run.view.Finished {
				text += "\n" + e.i18n.Tf(MsgTaskStatusCurrent, fmt.Sprintf("%s.%d", run.view.Key, run.view.Turn), progressText(run.view.Request, 120), formatDurationI18n(time.Since(run.view.StartedAt), e.i18n.CurrentLang()))
				break
			}
		}
	}
	for i, q := range queued {
		text += "\n" + e.i18n.Tf(MsgTaskStatusQueued, i+1, q.Key, e.i18n.T(queueEntryStatusKey(queueChoiceState(q.Status))), progressText(q.Request, 120))
	}
	return text
}
