package wecom

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type wsInboundJob struct {
	tokens     []*core.InboundAdmission
	ready      chan struct{}
	message    *core.Message // written before ready closes
	failed     bool
	preparedAt time.Time
	receivedAt time.Time
	mediaOnly  bool
	canMerge   bool
}

type wsInboundQueue struct {
	key  string
	jobs []*wsInboundJob
	wake chan struct{}
	stop chan struct{}
}

func (p *WSPlatform) inboundContext() context.Context {
	if p.ctx != nil {
		return p.ctx
	}
	return context.Background()
}

// The reader reserves the slot before starting a download. Only delivery to the
// engine is serialized per chat/user; downloads and WebSocket ACKs stay concurrent.
func (p *WSPlatform) enqueueInbound(key string, mediaOnly, canMerge bool, token *core.InboundAdmission, seconds int64, prepare func() (*core.Message, bool)) {
	job := &wsInboundJob{ready: make(chan struct{}), mediaOnly: mediaOnly, canMerge: canMerge, receivedAt: time.Now()}
	if token != nil {
		job.tokens = []*core.InboundAdmission{token}
	}
	p.inboundMu.Lock()
	if p.inboundStopped {
		p.inboundMu.Unlock()
		p.cancelJob(job)
		return
	}
	if p.inboundQueues == nil {
		p.inboundQueues = make(map[string]*wsInboundQueue)
	}
	queue := p.inboundQueues[key]
	if queue == nil {
		queue = &wsInboundQueue{key: key, wake: make(chan struct{}, 1), stop: make(chan struct{})}
		p.inboundQueues[key] = queue
		go p.runInboundQueue(queue)
	}
	queue.jobs = append(queue.jobs, job)
	select {
	case queue.wake <- struct{}{}:
	default:
	}
	p.inboundMu.Unlock()
	go func() {
		job.message, job.failed = prepare()
		if m := job.message; m != nil && seconds > 0 {
			m.SentAtMs = seconds * 1000
			if token != nil {
				m.UserMessageTimeMs = m.SentAtMs
			}
		}
		job.preparedAt = time.Now()
		close(job.ready)
	}()
}

func (p *WSPlatform) runInboundQueue(queue *wsInboundQueue) {
	defer func() {
		p.inboundMu.Lock()
		if p.inboundQueues[queue.key] == queue {
			delete(p.inboundQueues, queue.key)
		}
		rest := queue.jobs
		queue.jobs = nil
		p.inboundMu.Unlock()
		for _, j := range rest {
			p.cancelJob(j)
		}
	}()
	for {
		p.inboundMu.Lock()
		if len(queue.jobs) == 0 || p.inboundStopped {
			if p.inboundQueues[queue.key] == queue {
				delete(p.inboundQueues, queue.key)
			}
			p.inboundMu.Unlock()
			return
		}
		job := queue.jobs[0]
		queue.jobs = queue.jobs[1:]
		p.inboundMu.Unlock()
		if !p.awaitInboundJob(queue, job) {
			p.cancelJob(job)
			return
		}
		if job.message == nil {
			p.cancelJob(job)
			continue
		}
		if job.mediaOnly && p.attachmentMergeWindow > 0 {
			if !p.mergeInboundAttachments(queue, job) {
				p.cancelJob(job)
				return
			}
		}
		if job.failed {
			p.cancelJob(job)
			lang := core.NewI18n(core.DetectLanguage(job.message.Content))
			if err := p.Reply(p.inboundContext(), job.message.ReplyCtx, lang.T(core.MsgAttachmentReceiveFailed)); err != nil {
				slog.Warn("wecom-ws: report attachment receive failure", "error", err)
			}
			continue
		}
		job.message.UserName = p.memberDirectory.displayName(p.inboundContext(), job.message.UserID)
		if !p.deliverInboundInOrder(queue, job) {
			return
		}
	}
}

func (p *WSPlatform) awaitInboundJob(queue *wsInboundQueue, job *wsInboundJob) bool {
	select {
	case <-job.ready:
		return true
	case <-queue.stop:
		return false
	case <-p.inboundContext().Done():
		return false
	}
}

func (p *WSPlatform) mergeInboundAttachments(queue *wsInboundQueue, first *wsInboundJob) bool {
	deadline := first.preparedAt.Add(p.attachmentMergeWindow)
	for {
		p.inboundMu.Lock()
		var next *wsInboundJob
		if len(queue.jobs) > 0 {
			next = queue.jobs[0]
		}
		p.inboundMu.Unlock()
		if next == nil {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return true
			}
			timer := time.NewTimer(remaining)
			select {
			case <-queue.wake:
				timer.Stop()
				continue
			case <-timer.C:
				return true
			case <-queue.stop:
				timer.Stop()
				return false
			case <-p.inboundContext().Done():
				timer.Stop()
				return false
			}
		}
		if !next.canMerge || next.receivedAt.After(deadline) {
			return true
		}
		if !p.awaitInboundJob(queue, next) {
			return false
		}
		if next.message == nil {
			return true
		}
		p.inboundMu.Lock()
		queue.jobs = queue.jobs[1:]
		p.inboundMu.Unlock()
		next.message.Images = append(first.message.Images, next.message.Images...)
		next.message.Files = append(first.message.Files, next.message.Files...)
		first.tokens = append(first.tokens, next.tokens...)
		first.message = next.message // reply to the instruction, retaining all its context
		first.failed = first.failed || next.failed
		if !next.mediaOnly {
			return true
		}
		deadline = next.preparedAt.Add(p.attachmentMergeWindow)
	}
}

func (p *WSPlatform) deliverInboundInOrder(queue *wsInboundQueue, job *wsInboundJob) bool {
	msg := job.message
	accepted, done := make(chan struct{}), make(chan struct{})
	previous := msg.OnAccepted
	var once sync.Once
	msg.OnAccepted = func() {
		if previous != nil {
			previous()
		}
		once.Do(func() { close(accepted) })
	}
	go func() {
		defer close(done)
		if len(job.tokens) == 0 {
			p.handler(p, msg)
			return
		}
		if err := p.strictEngine.ReceiveAdmittedMessage(p, msg, job.tokens); err != nil {
			p.cancelJob(job)
			slog.Warn("wecom: ordered inbound claim rejected", "error", err)
		}
	}()
	select {
	case <-accepted:
		return true // the next message can queue without waiting for a reply ACK
	case <-done:
		return true // commands, question answers and rejected requests
	case <-queue.stop:
		return false
	case <-p.inboundContext().Done():
		return false
	}
}

func (p *WSPlatform) stopInboundQueues() {
	p.inboundMu.Lock()
	defer p.inboundMu.Unlock()
	p.inboundStopped = true
	for _, queue := range p.inboundQueues {
		close(queue.stop)
	}
	p.inboundQueues = nil
}

func (p *WSPlatform) cancelJob(job *wsInboundJob) {
	for _, token := range job.tokens {
		_ = p.strictEngine.CancelInbound(token)
	}
}
