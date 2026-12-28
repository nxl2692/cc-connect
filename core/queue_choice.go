package core

import (
	"context"
	"crypto/rand"
	"errors"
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
	newTask         bool
	chatKey         string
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
		state.currentTaskID = strings.ToUpper(rand.Text()[:10])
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
	c := &queueChoice{chatKey: msg.SessionKey, newTask: e.canSplitQueue(p, msg, state), id: strings.ToUpper(rand.Text()[:10]), userID: msg.UserID, platform: msg.Platform, targetTaskID: ensureQueueTaskIdentityLocked(state), targetTurnID: turnID, status: queueChoicePending}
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

func (e *Engine) replyQueueChoice(p Platform, replyCtx any, id string, depth int, summary string, newTask bool) {
	if sender, ok := p.(QueueChoiceCardSender); ok {
		if err := e.waitOutgoing(p); err != nil {
			return
		}
		buttons := []CardButton{DefaultBtn(e.i18n.T(MsgQueueCardKeep), "1"), PrimaryBtn(e.i18n.T(MsgQueueCardSteer), "2")}
		if newTask {
			buttons = append(buttons, DefaultBtn(e.i18n.T(MsgQueueNew), "3"))
		}
		hint := MsgQueueCardHint
		if newTask {
			hint = MsgQueueSplitHint
		}
		card := NewCard().
			Title(e.i18n.Tf(MsgQueueCardTitle, depth), "blue").
			Markdown(progressText(summary, 80)).
			Note(e.i18n.T(hint)).
			Buttons(buttons...).
			Build()
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		err := sender.ReplyQueueChoice(ctx, replyCtx, id, card)
		cancel()
		if err == nil {
			return
		}
		slog.Warn("queue card unavailable, using quoted text", "platform", p.Name(), "error", err)
	}
	e.reply(p, replyCtx, queueChoiceMessage(id, e.i18n.Tf(MsgQueueChoicePrompt, depth, progressText(summary, 160))))
}

// Successful button clicks replace the original prompt. A delivery that
// needs a quoted confirmation still gets a separately actionable message.
func (e *Engine) replyQueueResult(p Platform, msg *Message, id string, k MsgKey) {
	if msg.QueueCard != nil && e.replaceQueueCard(p, msg.QueueCard, k) && k != MsgQueueChoiceUnknown {
		return
	}
	e.sendQueueResultText(p, msg, id, k)
}

func (e *Engine) replaceQueueCard(p Platform, update *QueueCardUpdate, k MsgKey) bool {
	title, ok := queueCardTitles[k]
	if !ok || update.Replace == nil {
		return false
	}
	ctx, cancel := context.WithDeadline(e.ctx, update.Deadline)
	defer cancel()
	if e.outgoingRL != nil && e.outgoingRL.Wait(ctx, p.Name()) != nil {
		return false
	}
	if err := update.Replace(ctx, e.i18n.T(title)); err != nil {
		slog.Warn("queue card update failed", "platform", p.Name(), "error", err)
		return false
	}
	return true
}

var queueCardTitles = map[MsgKey]MsgKey{
	MsgQueueSplit: MsgQueueSplit, MsgQueueNotSplit: MsgQueueNotSplit,
	MsgQueueChoiceKeep:     MsgQueueCardKept,
	MsgQueueChoiceSending:  MsgQueueCardSelected,
	MsgQueueChoiceSteered:  MsgQueueCardSteered,
	MsgQueueChoiceStarted:  MsgQueueCardStarted,
	MsgQueueChoiceExpired:  MsgQueueCardExpired,
	MsgQueueChoiceEnded:    MsgQueueCardEnded,
	MsgQueueChoiceRejected: MsgQueueCardRejected,
	MsgQueueChoiceUnknown:  MsgQueueCardUnknown,
}

// Fast turns get their actual result on the card. If the agent needs more
// time, acknowledge only the user's selection before the edit window closes.
// The timer and the final result must never write twice using the same event.
func (e *Engine) queueSteerFeedback(p Platform, msg *Message, id string, starting bool) func(MsgKey) {
	reply := func(k MsgKey) { e.replyQueueResult(p, msg, id, k) }
	if msg.QueueCard == nil {
		if starting && msg.QueueChoiceID == "" {
			reply(MsgQueueChoiceSending)
		}
		return reply
	}
	updated := make(chan bool, 1)
	timer := time.AfterFunc(time.Until(msg.QueueCard.Deadline)-1500*time.Millisecond, func() {
		updated <- e.replaceQueueCard(p, msg.QueueCard, MsgQueueChoiceSending)
	})
	return func(k MsgKey) {
		if timer.Stop() {
			reply(k)
			return
		}
		if ok := <-updated; !ok || k != MsgQueueChoiceSteered {
			e.sendQueueResultText(p, msg, id, k)
		}
	}
}

func (e *Engine) sendQueueResultText(p Platform, msg *Message, id string, k MsgKey) {
	text := e.i18n.T(k)
	// An uncertain delivery requires a separate, explicit quoted confirmation.
	if msg.QueueChoiceID == "" || k == MsgQueueChoiceUnknown {
		text = queueChoiceMessage(id, text)
	}
	if msg.QueueChoiceID != "" {
		e.send(p, msg.ReplyCtx, text)
		return
	}
	e.reply(p, msg.ReplyCtx, text)
}

// Only explicit quotes and button callbacks count. A bare "1" or "2" remains
// an ordinary user message.
func (e *Engine) handleQueueChoice(p Platform, msg *Message, content, key string, sessions *SessionManager) bool {
	id := msg.QueueChoiceID
	if id == "" {
		id = quotedQueueChoiceID(msg.QuotedContent)
	} else {
		runMessageAccepted(msg)
	}
	if id == "" {
		return false
	}
	reply := func(k MsgKey) { e.replyQueueResult(p, msg, id, k) }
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
	if msg.QueueChoiceID == "" || content != "3" {
		content = parseQueueChoiceReply(content)
	}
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
	if c.status == queueChoiceQueued && msg.QueueChoiceID != "" {
		state.mu.Unlock()
		reply(MsgQueueChoiceKeep)
		return true
	}
	if msg.QueueChoiceID != "" && c.status == queueChoiceUnknown {
		state.mu.Unlock()
		reply(MsgQueueChoiceUnknown)
		return true
	}
	if content == "3" {
		e.splitQueueChoice(p, msg, state, c, q, sessions)
		return true
	}
	if c.status == queueChoiceUnknown && q.committedInboundReceipt != nil {
		if content != "1" {
			state.mu.Unlock()
			reply(MsgQueueChoiceUnknown)
			return true
		}
		// Strict admission takes its own lock before the session lock. Keep this
		// item reserved while re-arming the explicitly confirmed retry.
		c.status = queueChoiceSending
		state.mu.Unlock()
		rearmed := e.rearmBusySteerInbound(q.committedInboundReceipt)
		state.mu.Lock()
		if c.status != queueChoiceSending || state.stopped || !rearmed {
			if c.status == queueChoiceSending {
				c.status = queueChoiceUnknown
			}
			state.mu.Unlock()
			if rearmed {
				e.abandonQueuedReceipt(&q)
			}
			reply(MsgMessageAdmissionUnavailable)
			return true
		}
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
	if c.userID != msg.UserID || c.platform != msg.Platform || c.chatKey != msg.SessionKey {
		return MsgQueueChoiceOwner
	}
	if k := queueChoiceTerminalMessage(c.status); k != "" {
		return k
	}
	if len(msg.Images) != 0 || len(msg.Files) != 0 || (content != "1" && content != "2" && !(content == "3" && c.newTask && msg.QueueChoiceID != "")) {
		return MsgQueueChoiceInvalid
	}
	return ""
}

// The caller holds state.mu; this method releases it before any network I/O.
func (e *Engine) steerQueuedChoice(p Platform, msg *Message, state *interactiveState, c *queueChoice, q queuedMessage, key string, sessions *SessionManager) {
	reply := func(k MsgKey) { e.replyQueueResult(p, msg, c.id, k) }
	if c.status == queueChoiceUnknown {
		state.mu.Unlock()
		reply(MsgQueueChoiceUnknown)
		return
	}
	if !e.busyMessageAsk.Load() || ensureQueueTaskIdentityLocked(state) != c.targetTaskID {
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
	reply = e.queueSteerFeedback(p, msg, c.id, starting)
	prompt := e.buildSenderPrompt(q.content, q.userID, q.userName, q.msgPlatform, q.msgSessionKey, q.channelKey, q.sentAtMs)
	outcome := queueChoiceQueued
	var err error
	state, c, steerer, turnID := e.awaitOriginalQueueTurn(key, state, c)
	state.mu.Lock()
	session = state.busySession
	state.mu.Unlock()
	if steerer != nil {
		ctx, cancel := context.WithTimeout(e.ctx, busySteerAckTimeout)
		var res SteerResult
		res, err = e.sendBusySteer(ctx, pinnedChoice{steerer, turnID}, prompt, q)
		cancel()
		var rejected *SteerNotAcceptedError
		if errors.Is(err, errBusySteerAdmission) {
			outcome = queueChoiceExpired
		} else if err == nil && res.Disposition == SteerQueued {
			outcome = queueChoiceSteered
		} else if !errors.As(err, &rejected) {
			outcome = queueChoiceUnknown
		}
	}
	if err != nil {
		slog.Warn("queued message steering failed", "session", q.msgSessionKey, "outcome", outcome, "error", err)
	}
	state.mu.Lock()
	if steerer != nil {
		close(state.steerPending)
		state.steerPending = nil
	}
	// A concurrent recall or /stop owns the cancellation; never revive it.
	if c.status != queueChoiceSending || state.stopped {
		state.mu.Unlock()
		reply(MsgQueueChoiceExpired)
		return
	}
	k := MsgQueueChoiceRejected
	switch outcome {
	case queueChoiceSteered, queueChoiceExpired:
		if outcome == queueChoiceSteered {
			e.taskStatuses.Transition(q.msgSessionKey, q.messageID, TaskRunning)
			e.taskStatuses.Transition(q.msgSessionKey, q.messageID, TaskCompleted)
			c.status, k = queueChoiceSteered, MsgQueueChoiceSteered
			session.ClearAgentPrompt()
			session.AddHistoryWithMsgID("user", q.content, q.messageID)
			session.TouchUserActivity()
			e.progress.noteSupplement(session, c.progressTurn, requestSummary(q.content, q.images, q.files), time.Now())
		} else {
			e.taskStatuses.Transition(q.msgSessionKey, q.messageID, TaskFailed)
			c.status, k = queueChoiceExpired, MsgMessageAdmissionUnavailable
		}
		for i := range state.pendingMessages {
			if state.pendingMessages[i].choice == c {
				state.pendingMessages = slices.Delete(state.pendingMessages, i, i+1)
				break
			}
		}
	case queueChoiceQueued:
		c.status = queueChoiceQueued
	default:
		c.status, k = queueChoiceUnknown, MsgQueueChoiceUnknown
	}
	state.mu.Unlock()
	if outcome == queueChoiceSteered {
		sessions.SaveAsync()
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
			if !state.steerStarting && (state.steerHandoff || state.steerAdmissionClosed || state.steerUncertain) {
				state.mu.Unlock()
				return state, c, nil, ""
			}
			if turnID != "" && !state.steerStarting && state.steerPending == nil {
				state.steerPending = make(chan struct{})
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

func queuedMessageReady(q queuedMessage) bool {
	status := queueEntryStatus(q)
	return status != queueChoiceSending && status != queueChoiceUnknown
}

func hasReadyQueuedMessageLocked(state *interactiveState) bool {
	return slices.ContainsFunc(state.pendingMessages, queuedMessageReady)
}

// Called with state.mu held by every queue drain. Held entries do not block
// unrelated ready work; uncertain input is never silently resubmitted.
func (e *Engine) popReadyQueuedMessageLocked(state *interactiveState) (queuedMessage, bool) {
	for i := 0; i < len(state.pendingMessages); {
		q := state.pendingMessages[i]
		if !queuedMessageReady(q) {
			i++
			continue
		}
		state.pendingMessages = slices.Delete(state.pendingMessages, i, i+1)
		if !q.committedVoice && q.committedInboundReceipt == nil && !q.alreadySent && (q.choice == nil || !q.choice.allowLate) && e.isQueuedUserMessageStaleForDrainLocked(state, q.userMessageTimeMs) {
			if q.choice != nil {
				q.choice.status = queueChoiceExpired
			}
			e.taskStatuses.Transition(q.msgSessionKey, q.messageID, TaskFailed)
			continue
		}
		if q.choice != nil {
			q.choice.status = queueChoiceStarted
		}
		ensureQueueTaskIdentityLocked(state)
		state.currentTaskID = strings.ToUpper(rand.Text()[:10])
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
	if state.laneKey != "" {
		sessionKey = state.laneKey
	}
	stopped := state.stopped
	ready := hasReadyQueuedMessageLocked(state)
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

// The ordinary strict-admission handoff also owns explicitly selected queue items.
type pinnedChoice struct {
	sender ActiveTurnSteerer
	turn   string
}

func (pinnedChoice) SupportsBusySteer() bool { return true }
func (p pinnedChoice) SendBusySteer(ctx context.Context, prompt, id string, images []ImageAttachment, files []FileAttachment) (SteerResult, error) {
	return p.sender.SendPinnedSteer(ctx, p.turn, prompt, id, images, files)
}
