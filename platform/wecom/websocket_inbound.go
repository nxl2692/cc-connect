package wecom

import (
	"context"
	"sync"

	"github.com/chenhg5/cc-connect/core"
)

func (p *WSPlatform) inboundContext() context.Context {
	if p.ctx != nil {
		return p.ctx
	}
	return context.Background()
}

// Reserve a position on the reader goroutine before starting any download.
// Different sessions proceed independently and the reader can dispatch ACKs.
func (p *WSPlatform) enqueueInbound(key string, prepare func() *core.Message) {
	ctx := p.inboundContext()
	ready := make(chan struct{})
	p.inboundMu.Lock()
	if p.inboundTail == nil {
		p.inboundTail = make(map[string]chan struct{})
	}
	previous := p.inboundTail[key]
	p.inboundTail[key] = ready
	p.inboundMu.Unlock()

	go func() {
		release := sync.OnceFunc(func() {
			p.inboundMu.Lock()
			if p.inboundTail[key] == ready {
				delete(p.inboundTail, key)
			}
			close(ready)
			p.inboundMu.Unlock()
		})
		defer release()
		msg := prepare()
		// Even an empty download must wait its turn before releasing a successor.
		if previous != nil {
			select {
			case <-previous:
			case <-ctx.Done():
				return
			}
		}
		if msg == nil || ctx.Err() != nil {
			return
		}

		// Allow the next message to queue as soon as the engine accepts this
		// one. Commands and rejected messages release on handler return.
		msg.OnAccepted = release
		p.handler(p, msg)
	}()
}
