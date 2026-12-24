package core

import (
	"errors"
	"log/slog"
	"strings"
)

// DeferredReplySource is implemented by agents that keep messages while their
// backend is unreachable and deliver them later, possibly after a restart. The
// turn that accepted such a message is over by then, so its reply is sent to
// the conversation named by SessionOrigin.SessionKey. quote is a short excerpt
// of the message being answered. An error means that nothing was shown.
type DeferredReplySource interface {
	StartDeferredReplies(deliver func(sessionKey, quote, text string) error)
}

func (e *Engine) startDeferredReplies() {
	if source, ok := e.agent.(DeferredReplySource); ok {
		source.StartDeferredReplies(e.sendDeferredReply)
	}
}

func (e *Engine) sendDeferredReply(sessionKey, quote, text string) error {
	out, silent := resolveSilentReply(e.cleanAgentReply(strings.TrimSpace(text)))
	if silent || strings.TrimSpace(out) == "" {
		return nil
	}
	p, replyCtx, err := e.proactiveTarget(sessionKey)
	if err != nil {
		return err
	}
	e.platformLifecycleMu.Lock()
	ready := e.platformReady[p] && !e.stopping
	e.platformLifecycleMu.Unlock()
	if !ready {
		return errors.New("platform unavailable")
	}
	if quote != "" {
		out = "> " + quote + "\n\n" + out
	}
	for i, chunk := range SplitMessageCodeFenceAware(out, maxPlatformMessageLen) {
		if err := e.sendWithError(p, replyCtx, chunk); err != nil {
			if i == 0 {
				return err
			}
			// Retrying would repeat the chunks already shown.
			slog.Warn("deferred reply cut short", "session", sessionKey, "error", err)
			return nil
		}
	}
	return nil
}
