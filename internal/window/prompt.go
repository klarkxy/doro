package window

import (
	"context"
	"sync/atomic"

	"github.com/klarkxy/doro/internal/console"
)

// Prompt is a one-shot address for a user.ask on an asynchronous frontend.
// Keep the original pointer with the editor that opened it. Even identical
// questions within one submission must not share a reply queue.
type Prompt struct {
	Request UserAskRequest
	*promptState
}

// Copies of a UI message share one delivery slot. Request is display
// metadata only and cannot redirect the reply.
type promptState struct {
	owner   console.SubmissionID
	ctx     context.Context
	claimed atomic.Bool
	answer  chan UserAskReply
}

// Done closes on reply or cancellation. A delayed frontend should check this
// before displaying a queued prompt.
func (p *Prompt) Done() <-chan struct{} { return p.ctx.Done() }

// Reply accepts a value once, only from the originating submission. It does
// not block the event loop. Cancellation still wins before JS resumes.
func (p *Prompt) Reply(from console.SubmissionID, value UserAskReply) bool {
	if p == nil || p.promptState == nil || from != p.owner || p.ctx.Err() != nil || !p.claimed.CompareAndSwap(false, true) {
		return false
	}
	p.answer <- value
	return true
}

// PromptAsker bridges the borrowed JS floor to an event loop. Cancel the
// submission context on shutdown so a queued or visible prompt can unwind.
func PromptAsker(prompts chan<- *Prompt) UserAsker {
	if prompts == nil {
		return UnattendedUserAsker("window")
	}
	return func(ctx context.Context, req UserAskRequest) (UserAskReply, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		p := &Prompt{Request: req, promptState: &promptState{owner: req.Submission, ctx: ctx, answer: make(chan UserAskReply, 1)}}
		select {
		case <-ctx.Done():
			return UserAskReply{}, ctx.Err()
		case prompts <- p:
		}
		select {
		case <-ctx.Done():
			return UserAskReply{}, ctx.Err()
		case value := <-p.answer:
			if err := ctx.Err(); err != nil {
				return UserAskReply{}, err
			}
			return value, nil
		}
	}
}
