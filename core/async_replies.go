package core

import (
	"errors"
	"log/slog"
	"strings"
)

// AsyncReplySource watches for final replies independently of interactive
// sessions. Stop must stop the watcher. A nil delivery error consumes a reply.
type AsyncReplySource interface {
	AsyncRepliesEnabled() bool
	StartAsyncReplies(deliver func(string) error)
}

// OwnerDMPlatform supplies a private reply context even on a cold start.
// It must decline ambiguous destinations and group-only configurations.
type OwnerDMPlatform interface {
	OwnerReplyContext(adminFrom string) (any, bool)
}

func (e *Engine) startAsyncReplies() {
	source, ok := e.agent.(AsyncReplySource)
	if !ok || !source.AsyncRepliesEnabled() {
		return
	}
	var target Platform
	for _, p := range e.platforms {
		if _, ok := p.(OwnerDMPlatform); !ok {
			continue
		}
		if target != nil {
			slog.Warn("async replies disabled: multiple owner platforms", "project", e.name)
			return
		}
		target = p
	}
	if target == nil {
		slog.Warn("async replies disabled: no owner platform", "project", e.name)
		return
	}

	// Task cards retain the originating platform and reply context. A bot
	// wake has no originating message, so never fall back to an arbitrary
	// interactive session (which could be a group).
	source.StartAsyncReplies(func(text string) error {
		out, silent := resolveSilentReply(e.cleanAgentReply(strings.TrimSpace(text)))
		if silent || strings.TrimSpace(out) == "" {
			return nil
		}
		e.platformLifecycleMu.Lock()
		ready := e.platformReady[target] && !e.stopping
		e.platformLifecycleMu.Unlock()
		if !ready {
			return errors.New("owner platform unavailable")
		}
		e.userRolesMu.RLock()
		admin := e.adminFrom
		e.userRolesMu.RUnlock()
		rc, ok := target.(OwnerDMPlatform).OwnerReplyContext(admin)
		if !ok {
			return errors.New("no unique owner DM")
		}
		for _, chunk := range SplitMessageCodeFenceAware(out, maxPlatformMessageLen) {
			if err := e.sendWithError(target, rc, chunk); err != nil {
				return err
			}
		}
		return nil
	})
}
