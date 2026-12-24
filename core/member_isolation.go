package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Member isolation: some agents put every conversation into one shared remote
// chat unless it is bound to a chat of its own. For such an agent only the
// people in admin_from may use the shared chat. Everyone else ("members") is
// confined to the session bound to their group or, in a private chat, to
// their own user ID, and is refused when there is none.

// SessionNotProvisionedMessage is the whole reply to a member without a
// usable bound session. It deliberately says nothing about the configuration.
const SessionNotProvisionedMessage = "尚未开通"

// ErrSessionNotProvisioned reports that a member has no usable bound session.
// It must never be answered by falling back to another session.
var ErrSessionNotProvisioned = errors.New(SessionNotProvisionedMessage)

// Values of SessionOrigin.ChatType, Message.ChatType and CardClick.ChatType.
const (
	ChatTypePrivate = "p2p"
	ChatTypeGroup   = "group"
)

// SessionOrigin says who a session is started for and where they are writing.
// A session key alone cannot: shared and thread keys carry no user, and no key
// tells a private chat from a group.
type SessionOrigin struct {
	Platform string
	UserID   string
	ChatID   string
	ChatType string // ChatTypePrivate, ChatTypeGroup, or "" when unknown
	Admin    bool   // UserID is in admin_from

	SessionKey string // conversation to answer in when no turn is running
}

// MemberSessionIsolator is implemented by agents with a shared default session.
// ResolveSessionBinding returns the remote session bound to the origin, "" for
// an admin who uses the default session, or ErrSessionNotProvisioned.
// Implementing it also turns on the member command and card restrictions.
type MemberSessionIsolator interface {
	ResolveSessionBinding(origin SessionOrigin) (string, error)
}

// SenderNamer supplies a configured display name for a user ID, or "".
type SenderNamer interface {
	SenderDisplayName(userID string) string
}

type sessionOriginKey struct{}

// WithSessionOrigin carries the origin into Agent.StartSession.
func WithSessionOrigin(ctx context.Context, origin SessionOrigin) context.Context {
	return context.WithValue(ctx, sessionOriginKey{}, origin)
}

// SessionOriginFrom returns the origin StartSession was called for.
func SessionOriginFrom(ctx context.Context) (SessionOrigin, bool) {
	origin, ok := ctx.Value(sessionOriginKey{}).(SessionOrigin)
	return origin, ok
}

// CardClick identifies the person behind a card callback. Every field comes
// from the platform's event, never from the values stored in the card.
type CardClick struct {
	UserID   string
	UserName string
	ChatID   string
	ChatType string
}

// CardClickHandler is CardNavigationHandler with the clicker's identity.
type CardClickHandler func(action, sessionKey string, click CardClick) *Card

// CardClickGuard returns the notice to show instead of performing a card
// action, or "" when the clicker may perform it.
type CardClickGuard func(action, sessionKey string, click CardClick) string

// CardClickNavigable is implemented by platforms that identify the clicker.
// Without it, an agent with member isolation accepts no card actions at all.
type CardClickNavigable interface {
	SetCardClickHandlers(handle CardClickHandler, guard CardClickGuard)
}

// chatKindLookupTimeout stays below the time a platform has to answer a click.
const chatKindLookupTimeout = 1500 * time.Millisecond

// memberCommands are the only commands a member may run.
var memberCommands = map[string]bool{"help": true, "whoami": true, "stop": true}

// memberCardActions are the act: callbacks a member may use, and only on cards
// in their own bound private chat.
var memberCardActions = map[string]bool{
	"/decision": true, "/decision-form": true, "/decision-all": true,
	"/form-submit": true, "/retry": true, "/stop": true,
}

func (e *Engine) memberIsolator() MemberSessionIsolator {
	iso, _ := e.agent.(MemberSessionIsolator)
	return iso
}

func isAutomatedInput(msg *Message) bool {
	id := strings.ToLower(strings.TrimSpace(msg.UserID))
	return msg.scheduledPrompt || automationUserIDs[id] || strings.HasPrefix(id, "relay:")
}

// messageOrigin identifies the sender of an input. Automated input has no
// sender of its own and acts for the person its session belongs to.
func (e *Engine) messageOrigin(msg *Message) SessionOrigin {
	if isAutomatedInput(msg) {
		return e.originForKey(msg.SessionKey)
	}
	return e.completeOrigin(SessionOrigin{
		Platform: extractPlatformName(msg.SessionKey),
		UserID:   msg.UserID, ChatID: msg.ChatID, ChatType: msg.ChatType,
	}, msg.SessionKey)
}

// originForKey identifies the person a session key belongs to, preferring what
// was recorded with their last accepted message.
func (e *Engine) originForKey(sessionKey string) SessionOrigin {
	o := SessionOrigin{Platform: extractPlatformName(sessionKey), ChatID: extractChannelID(sessionKey)}
	if meta := e.sessions.GetUserMeta(sessionKey); meta != nil {
		o.UserID, o.ChatType = meta.UserID, meta.ChatType
	}
	if o.UserID == "" {
		o.UserID = extractUserID(sessionKey)
		if !e.isAdmin(o.UserID) {
			// The key's last part may be a thread rather than a person.
			if user, err := e.privateChatUser(sessionKey); err == nil {
				o.UserID, o.ChatType = user, ChatTypePrivate
			} else if errors.Is(err, ErrNotPrivateChat) {
				o.ChatType = ChatTypeGroup
			}
		}
	}
	return e.completeOrigin(o, sessionKey)
}

func (e *Engine) completeOrigin(o SessionOrigin, sessionKey string) SessionOrigin {
	if o.ChatID == "" {
		o.ChatID = extractChannelID(sessionKey)
	}
	o.Admin = e.isAdmin(o.UserID)
	o.SessionKey = sessionKey
	if o.ChatType == "" && o.ChatID == extractChannelID(sessionKey) {
		if meta := e.sessions.GetUserMeta(sessionKey); meta != nil {
			o.ChatType = meta.ChatType
		}
	}
	if o.ChatType == "" && !o.Admin && o.UserID != "" {
		_, err := e.privateChatUser(o.Platform + ":" + o.ChatID + ":" + o.UserID)
		switch {
		case err == nil:
			o.ChatType = ChatTypePrivate
		case errors.Is(err, ErrNotPrivateChat):
			o.ChatType = ChatTypeGroup
		}
	}
	return o
}

func (e *Engine) privateChatUser(sessionKey string) (string, error) {
	resolver, ok := e.platformForName(extractPlatformName(sessionKey)).(PrivateChatResolver)
	if !ok {
		return "", ErrNotSupported
	}
	ctx, cancel := context.WithTimeout(e.ctx, chatKindLookupTimeout)
	defer cancel()
	return resolver.PrivateChatUser(ctx, sessionKey)
}

// sessionBinding returns the remote session a session must use, or "" when it
// is free to choose. An error means no session may be started or reused.
func sessionBinding(agent Agent, origin SessionOrigin, sessionKey string) (string, error) {
	iso, ok := agent.(MemberSessionIsolator)
	if !ok {
		return pinnedSessionIDFor(agent, sessionKey), nil
	}
	return resolveBinding(iso, origin)
}

func resolveBinding(iso MemberSessionIsolator, origin SessionOrigin) (string, error) {
	id, err := iso.ResolveSessionBinding(origin)
	if err != nil {
		return "", err
	}
	id = strings.TrimSpace(id)
	if id == "" && !origin.Admin {
		return "", ErrSessionNotProvisioned
	}
	return id, nil
}

func (e *Engine) startAgentSession(agent Agent, origin SessionOrigin, id string) (AgentSession, error) {
	ctx := e.ctx
	if _, ok := agent.(MemberSessionIsolator); ok {
		ctx = WithSessionOrigin(ctx, origin)
	}
	return agent.StartSession(ctx, id)
}

// keyBelongsToChat rejects a session key, possibly read from a card, that
// names another chat than the one the event came from. A private chat may also
// be addressed by its user ID, as bot menus do.
func keyBelongsToChat(sessionKey string, o SessionOrigin) bool {
	channel := extractChannelID(sessionKey)
	return channel != "" && (channel == o.ChatID || (o.ChatType == ChatTypePrivate && channel == o.UserID))
}

func isCardAnswer(msg *Message) bool {
	return msg.IsPermissionResponse || strings.HasPrefix(strings.TrimSpace(msg.Content), "askq:")
}

// admitMember enforces member isolation on one inbound message before it can
// reach a command, a pending question or a session. content is the text after
// alias resolution. ok is false when the message was refused and answered;
// noAnswers means it may not answer a pending permission or question.
func (e *Engine) admitMember(p Platform, msg *Message, content string) (ok, noAnswers bool) {
	iso := e.memberIsolator()
	if iso == nil || isAutomatedInput(msg) {
		return true, false
	}
	origin := e.messageOrigin(msg)
	if origin.Admin {
		e.noteOrigin(msg.SessionKey, origin)
		return true, false
	}
	refuse := func(reason, text string) (bool, bool) {
		slog.Info("audit: member_blocked", "user_id", msg.UserID, "platform", msg.Platform,
			"project", e.name, "session", msg.SessionKey, "reason", reason)
		e.reply(p, msg.ReplyCtx, text)
		return false, true
	}
	command := ""
	if strings.HasPrefix(content, "/") {
		name := commandName(content)
		command = matchPrefix(name, builtinCommands)
		if !memberCommands[command] {
			return refuse("command", fmt.Sprintf(e.i18n.T(MsgAdminRequired), "/"+name))
		}
		if command != "stop" {
			return true, true // answered locally, without touching any session
		}
	}
	bound, err := resolveBinding(iso, origin)
	if err != nil || !keyBelongsToChat(msg.SessionKey, origin) {
		return refuse("not_provisioned", SessionNotProvisionedMessage)
	}
	private := origin.ChatType == ChatTypePrivate
	if isCardAnswer(msg) && !private {
		return refuse("card", e.i18n.T(MsgCardAdminOnly))
	}
	e.noteOrigin(msg.SessionKey, origin)
	if command == "" {
		e.closeForeignSession(msg.SessionKey, bound)
	}
	return true, !private
}

func commandName(content string) string {
	fields := strings.Fields(content)
	if len(fields) == 0 {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(fields[0], "/"))
}

// closeForeignSession drops a live process that runs another remote session
// than the member's own, left from when they were an admin. A busy one would
// otherwise take their message as a steer.
func (e *Engine) closeForeignSession(sessionKey, bound string) {
	key := e.interactiveKeyForSessionKey(sessionKey)
	e.interactiveMu.Lock()
	state := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	live := state.agentSession
	state.mu.Unlock()
	if live == nil {
		return
	}
	if id := live.CurrentSessionID(); id != "" && id != bound {
		slog.Warn("member session was running an unbound chat; closing it", "session", sessionKey)
		e.cleanupInteractiveState(key, state)
	}
}

// noteOrigin remembers who a session key serves, for timers, relays and
// decision deliveries that arrive later without a sender.
func (e *Engine) noteOrigin(sessionKey string, o SessionOrigin) {
	if e.sessions.noteOrigin(sessionKey, o.UserID, o.ChatType) {
		e.sessions.Save()
	}
}

// guardCardClick is the CardClickGuard of this engine.
func (e *Engine) guardCardClick(action, sessionKey string, click CardClick) string {
	iso := e.memberIsolator()
	if iso == nil || e.isAdmin(click.UserID) {
		return ""
	}
	kind, body, _ := strings.Cut(action, ":")
	name, args, _ := strings.Cut(body, " ")
	allowed := false
	switch kind {
	case "nav":
		allowed = click.UserID != "" && (name == "/help" || name == "/whoami")
	case "cmd":
		id := ""
		if strings.HasPrefix(body, "/") {
			id = matchPrefix(commandName(body), builtinCommands)
		}
		allowed = id == "help" || id == "whoami" || (memberCommands[id] && e.ownsPrivateSession(iso, sessionKey, click))
	case "perm", "askq":
		allowed = e.ownsPrivateSession(iso, sessionKey, click)
	case "act":
		allowed = memberCardActions[name] && e.ownsCard(name, args, sessionKey) && e.ownsPrivateSession(iso, sessionKey, click)
	}
	if allowed {
		return ""
	}
	slog.Info("audit: card_blocked", "user_id", click.UserID, "project", e.name,
		"session", sessionKey, "action", CardActionForLog(action))
	return e.i18n.T(MsgCardAdminOnly)
}

// ownsPrivateSession reports whether the click came from the private chat of a
// member with a bound session, on a card of that same chat.
func (e *Engine) ownsPrivateSession(iso MemberSessionIsolator, sessionKey string, click CardClick) bool {
	if click.UserID == "" || click.ChatID == "" {
		return false
	}
	o := e.completeOrigin(SessionOrigin{Platform: extractPlatformName(sessionKey),
		UserID: click.UserID, ChatID: click.ChatID, ChatType: click.ChatType}, sessionKey)
	if o.ChatType != ChatTypePrivate || !keyBelongsToChat(sessionKey, o) {
		return false
	}
	_, err := resolveBinding(iso, o)
	return err == nil
}

// ownsCard reports whether a decision or form named by a callback was sent to
// this session.
func (e *Engine) ownsCard(name, args, sessionKey string) bool {
	if name == "/retry" || name == "/stop" {
		return true // both act only on sessionKey
	}
	fields := strings.Fields(args)
	if e.decisions == nil || len(fields) == 0 {
		return false
	}
	d := e.decisions.Get(fields[0])
	return d != nil && d.Project == e.name && d.SessionKey == sessionKey
}

// handleCardClick performs a card action for an identified clicker.
func (e *Engine) handleCardClick(action, sessionKey string, click CardClick) *Card {
	if notice := e.guardCardClick(action, sessionKey, click); notice != "" {
		return &Card{Toast: notice}
	}
	if e.memberIsolator() != nil && !e.isAdmin(click.UserID) {
		switch action {
		case "act:/stop":
			// The usual answer is a status card, which describes the project.
			e.executeCardAction("/stop", "", sessionKey)
			return &Card{Toast: e.i18n.T(MsgExecutionStopped)}
		case "nav:/whoami":
			return e.renderWhoamiCard(&Message{SessionKey: sessionKey, UserID: click.UserID,
				Platform: extractPlatformName(sessionKey)})
		}
	}
	return e.navigateCard(action, sessionKey, e.decisionActor(click))
}

// DecisionActor is the person who answered a card.
type DecisionActor struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Role string `json:"role,omitempty"`
}

// Line is the audit line forwarded with an answer, "" when nobody is known.
func (a *DecisionActor) Line() string {
	if a == nil || a.ID == "" {
		return ""
	}
	return fmt.Sprintf("\n[操作人 sender_id=%s sender_name=\"%s\" role=%s]", a.ID, headerSafeName(a.Name), a.Role)
}

func (e *Engine) decisionActor(click CardClick) *DecisionActor {
	if e.memberIsolator() == nil || click.UserID == "" {
		return nil
	}
	return &DecisionActor{ID: click.UserID, Name: e.senderName(click.UserID, click.UserName), Role: e.senderRole(click.UserID)}
}

func (e *Engine) senderRole(userID string) string {
	if e.isAdmin(userID) {
		return "owner"
	}
	return "member"
}

// senderName prefers the configured name over the platform's lookup.
func (e *Engine) senderName(userID, platformName string) string {
	if namer, ok := e.agent.(SenderNamer); ok {
		if name := strings.TrimSpace(namer.SenderDisplayName(userID)); name != "" {
			return name
		}
	}
	return platformName
}

func headerSafeName(name string) string {
	return strings.NewReplacer(`"`, `'`, "\n", " ", "\r", "").Replace(name)
}

// firstActor reads the optional actor argument of the DecisionStore methods.
func firstActor(by []*DecisionActor) *DecisionActor {
	if len(by) == 0 {
		return nil
	}
	return by[0]
}

// errAmbiguousSend refuses to guess a recipient among several sessions.
func errAmbiguousSend(attachments bool) error {
	if attachments {
		return errors.New("multiple active sessions; must specify --session to send attachments")
	}
	return errors.New("multiple active sessions; must specify --session")
}
