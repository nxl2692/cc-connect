package core

import (
	"slices"
	"time"
)

// Called under state.mu. Recheck at click time as policy may have changed.
func (e *Engine) canSplitQueue(p Platform, msg *Message, state *interactiveState) bool {
	if !e.backgroundCommandsAvailable() || state.backgroundState() ||
		sharedSessionCommand(p, msg.SessionKey, "bg") || !sessionActorAllowed(p, msg.SessionKey, msg.UserID) ||
		e.disabledCmdsFor(msg.UserID)["bg"] || (isPrivilegedCommandInvocation("bg", nil) && !e.isAdmin(msg.UserID)) {
		return false
	}
	if a, ok := state.agent.(ConcurrentSessionAgent); ok && !a.SupportsConcurrentSessions() {
		return false
	}
	return state.agent != nil && (state.currentActorID == "" || state.currentActorID == msg.UserID)
}

// The old lane retains its active task and every other pending entry. Do not
// call ReceiveMessage again: the source message already owns its admission.
func (e *Engine) splitQueueChoice(p Platform, msg *Message, state *interactiveState, c *queueChoice, q queuedMessage, sm *SessionManager) {
	var session *Session
	var gen uint64
	lane, workspace, agent := state.laneKey, state.workspaceDir, state.agent
	i := slices.IndexFunc(state.pendingMessages, func(item queuedMessage) bool { return item.choice == c })
	reject := func() {
		c.status = queueChoiceQueued
		state.mu.Unlock()
		e.replyQueueResult(p, msg, c.id, MsgQueueNotSplit)
	}
	if !e.canSplitQueue(p, msg, state) || !e.busyMessageAsk.Load() || i < 0 ||
		state.busySession == nil || !state.busySession.Busy() || state.agentSession == nil || !state.agentSession.Alive() ||
		lane == "" || lane != e.messageLaneKey(msg) || sm.ActiveSession(lane) != state.busySession ||
		ensureQueueTaskIdentityLocked(state) != c.targetTaskID || state.steerPending != nil || state.steerUncertain ||
		state.steerHandoff || state.steerAdmissionClosed || state.pending != nil || state.completionDelivered {
		reject()
		return
	}
	_, limit := e.backgroundSettings()
	old, next, err := sm.rotateForeground(q.msgSessionKey, lane, "default", LaneStatusRunning, state.currentQuestion, workspace, limit, func(fresh *Session, l *Lane) {
		session = fresh
		gen, _ = fresh.TryLock()
		l.Question = truncateLaneQuestion(q.content)
		l.StartedAt = time.Now()
		l.setStatus(LaneStatusRunning, "", l.StartedAt)
	})
	if err != nil {
		reject()
		return
	}
	state.pendingMessages = slices.Delete(state.pendingMessages, i, i+1)
	c.status = queueChoiceStarted
	state.laneID = old.ID
	state.background.Store(true)
	progress := state.liveProgress
	state.mu.Unlock()
	if progress != nil {
		go progress.background()
	}

	key := e.laneInteractiveKey(next)
	request := &Message{
		MessageID: q.messageID, Platform: q.msgPlatform, SessionKey: q.msgSessionKey, LaneKey: next.Key,
		ChannelKey: q.channelKey, ChatID: msg.ChatID, ChatType: msg.ChatType, ChatName: q.chatName,
		UserID: q.userID, UserName: q.userName, Content: q.content,
		Images: q.images, Files: q.files, ReplyCtx: q.replyCtx,
		UserMessageTimeMs: q.userMessageTimeMs, SentAtMs: q.sentAtMs, SilentEmpty: q.silentEmpty,
		committedVoiceReceipt: q.committedVoiceReceipt, committedInboundReceipt: q.committedInboundReceipt,
	}
	session.TouchUserActivity()
	if e.autoNameSessions.Load() {
		sm.ApplyAutoName(session, sessionAutoName(request))
	}
	e.ensureQueueState(key, q.platform, q.replyCtx, session, agent)
	e.noteUserMessageAccepted(key, q.userMessageTimeMs)
	e.usage.begin(request, session, gen, time.Now())
	go e.processInteractiveMessageWith(q.platform, request, session, agent, sm, key, workspace, q.msgSessionKey, next.Key, gen)
	state.stopTypingIndicator()
	e.logBackgroundUsage()
	e.replyQueueResult(p, msg, c.id, MsgQueueSplit)
}
