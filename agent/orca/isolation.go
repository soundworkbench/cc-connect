package orca

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// ResolveSessionBinding implements core.MemberSessionIsolator. Groups are bound
// by chat ID, private chats by the sender. Only an admin may be left unbound,
// which means the bot's Home Chat.
func (a *Agent) ResolveSessionBinding(o core.SessionOrigin) (string, error) {
	private := o.ChatType == core.ChatTypePrivate
	if private {
		if id := a.userSessionMap[o.UserID]; id != "" {
			return id, nil
		}
	}
	if !private || o.Admin {
		if id := a.chatSessionMap[o.ChatID]; id != "" {
			return id, nil
		}
	}
	if o.Admin {
		return "", nil
	}
	return "", core.ErrSessionNotProvisioned
}

// SenderDisplayName implements core.SenderNamer from user_name_map.
func (a *Agent) SenderDisplayName(userID string) string { return a.userNameMap[userID] }

func bareSessionID(id string) string {
	return strings.TrimPrefix(strings.TrimSpace(id), "orca_session_id:")
}

func (a *Agent) isUserSessionID(chatID string) bool {
	for _, target := range a.userSessionMap {
		if bareSessionID(target) == bareSessionID(chatID) {
			return true
		}
	}
	return false
}

// exclusiveSessions drops every user whose session is also bound to another
// user or to a group. They are refused until the configuration is corrected,
// instead of reading each other's conversation.
func exclusiveSessions(users, chats map[string]string) map[string]string {
	uses := make(map[string]int)
	for _, m := range []map[string]string{users, chats} {
		for _, id := range m {
			uses[bareSessionID(id)]++
		}
	}
	dropped := 0
	for user, id := range users {
		if uses[bareSessionID(id)] > 1 {
			delete(users, user)
			dropped++
		}
	}
	if dropped > 0 {
		slog.Error("orca: user_session_map entries share a session and are ignored", "entries", dropped)
	}
	return users
}

// authorizeStart checks the session a member is about to start and reports
// whether it is a member's private one. It never substitutes another session.
func (a *Agent) authorizeStart(ctx context.Context, id string) (private bool, err error) {
	origin, known := core.SessionOriginFrom(ctx)
	if known && origin.Admin {
		return false, nil
	}
	if known {
		bound, err := a.ResolveSessionBinding(origin)
		if err != nil {
			return false, err
		}
		if id == "" || id != bound {
			return false, core.ErrSessionNotProvisioned
		}
	}
	if !a.isUserSessionID(id) {
		return false, nil
	}
	err = a.verifyPrivateSession(ctx, a.client(), id)
	if known && a.outbox != nil && errors.Is(err, errOrcaOffline) {
		// The binding is configured and exclusive. Until the session has been
		// verified, which precedes every send, it can only keep messages.
		return true, nil
	}
	return true, err
}

// verifyPrivateSession fails unless the bot lists the session as open and as
// something other than its Home Chat. Orca closes idle chats on its own, so a
// closed session of this bot is reopened first. No other session is ever used.
func (a *Agent) verifyPrivateSession(ctx context.Context, c *orcaClient, id string) error {
	chats, err := c.listChats(ctx, a.botID)
	if err != nil {
		return a.privateSessionError(ctx, "chat lookup", err)
	}
	ch, found := findChat(chats, id)
	if !found || (ch.Closed && !ch.Home) {
		if chats, err = c.listAllChats(ctx, a.botID); err != nil {
			return a.privateSessionError(ctx, "closed chat lookup", err)
		}
		ch, found = findChat(chats, id)
		if found && !ch.Home {
			// It may have been reopened since the first lookup.
			if ch.Closed {
				if err := c.openChat(ctx, a.botID, ch.ID); err != nil {
					return a.privateSessionError(ctx, "chat reopening", err)
				}
				slog.Info("orca: reopened a member session", "bot", a.botID)
			}
			if chats, err = c.listChats(ctx, a.botID); err != nil {
				return a.privateSessionError(ctx, "reopened chat lookup", err)
			}
			ch, found = findChat(chats, id)
		}
	}
	if found && !ch.Closed && !ch.Home {
		return nil
	}
	slog.Warn("orca: a member session is closed, missing or the Home Chat", "bot", a.botID)
	return fmt.Errorf("%w: bound chat unavailable", core.ErrSessionNotProvisioned)
}

// privateSessionError refuses a member session after a failed command. It
// includes errOrcaOffline if Orca did not answer, so that messages are kept.
func (a *Agent) privateSessionError(ctx context.Context, step string, err error) error {
	slog.Warn("orca: cannot verify a member session", "bot", a.botID, "step", step, "error", err)
	if ctx.Err() == nil && unreachable(err) {
		return fmt.Errorf("%w: %s failed: %w", core.ErrSessionNotProvisioned, step, errOrcaOffline)
	}
	return fmt.Errorf("%w: %s failed", core.ErrSessionNotProvisioned, step)
}

// findChat returns the chat with the given ID. An entry that marks it as the
// Home Chat takes precedence.
func findChat(chats []orcaChat, id string) (match orcaChat, found bool) {
	for _, ch := range chats {
		if bareSessionID(ch.ID) != bareSessionID(id) {
			continue
		}
		if ch.Home {
			return ch, true
		}
		if !found {
			match, found = ch, true
		}
	}
	return match, found
}

func (s *Session) verifyPrivate() error {
	if !s.private {
		return nil
	}
	return s.agent.verifyPrivateSession(s.ctx, s.client, s.CurrentSessionID())
}
