package core

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

type turnSender interface {
	Send(string, string, []ImageAttachment, []FileAttachment) error
}

// GeneratedFileTurn owns only the deliverables of one accepted question.
// Finish never treats a path in the answer as permission to read that path.
type GeneratedFileTurn interface {
	turnSender
	Finish(text string, maxBytes int64, send func(FileAttachment) error) (clean string, sent bool, err error)
	Close()
}

type generatedFileSession interface {
	NewFileTurn() (GeneratedFileTurn, error)
}

type generatedFilePlatform interface {
	AutoSendFiles() bool
	SendGeneratedFile(context.Context, any, FileAttachment) error
}

func (e *Engine) fileTurn(p Platform, session AgentSession) (turnSender, GeneratedFileTurn) {
	destination, ok := p.(generatedFilePlatform)
	source, supported := session.(generatedFileSession)
	if !ok || !supported || !destination.AutoSendFiles() || !e.display.FinalOnly || e.attachmentSendDisabled.Load() {
		return session, nil
	}
	files, err := source.NewFileTurn()
	if err != nil {
		slog.Warn("cannot prepare turn output directory", "error", err)
		return session, nil
	}
	return files, files
}

func (e *Engine) SetGeneratedFileLimit(limit int64) {
	e.generatedFileLimit.Store(limit)
}

func (e *Engine) deliverTurnFiles(files GeneratedFileTurn, state *interactiveState, p Platform, replyCtx any, text string, status ResultStatus) string {
	defer files.Close()
	if isSilentReply(text) || state.isStopped() {
		return text
	}
	limit := e.generatedFileLimit.Load()
	if limit <= 0 {
		limit = DefaultMaxAttachmentSize
	}
	target, ok := p.(generatedFilePlatform)
	clean, sent, err := files.Finish(text, limit, func(file FileAttachment) error {
		if !ok || status != ResultStatusSuccess || !target.AutoSendFiles() || e.attachmentSendDisabled.Load() {
			return ErrAttachmentSendDisabled
		}
		if err := e.waitOutgoing(p); err != nil {
			return err
		}
		if state.isStopped() {
			return context.Canceled
		}
		ctx, cancel := context.WithTimeout(e.ctx, 2*time.Minute)
		defer cancel()
		return target.SendGeneratedFile(ctx, replyCtx, file)
	})
	if err != nil {
		slog.Warn("generated attachment delivery incomplete", "error", err)
		return strings.TrimSpace(clean + "\n\n" + e.i18n.T(MsgOutputFileFailed))
	}
	if sent && strings.TrimSpace(clean) == "" {
		return e.i18n.T(MsgOutputFileSent)
	}
	return clean
}
