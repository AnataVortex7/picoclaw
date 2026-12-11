//go:build whatsapp_native

package whatsapp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/sipeed/picoclaw/pkg/persona"
)

// personaTransport lets the persona engine send through this channel with a
// pre-generated message id (so our own echo can be told apart from the owner),
// show "typing...", and map phone numbers <-> LIDs.
type personaTransport struct{ c *WhatsAppNativeChannel }

func (t *personaTransport) cli() *whatsmeow.Client {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	return t.c.client
}

func (t *personaTransport) NewMessageID() string {
	if cl := t.cli(); cl != nil {
		return string(cl.GenerateMessageID())
	}
	return fmt.Sprintf("PC%d", time.Now().UnixNano())
}

func (t *personaTransport) SendText(ctx context.Context, chatID, msgID, text string) error {
	cl := t.cli()
	if cl == nil || !cl.IsConnected() || cl.Store == nil || cl.Store.ID == nil {
		return fmt.Errorf("whatsapp not connected")
	}
	to, err := parseJID(chatID)
	if err != nil {
		return err
	}
	_, err = cl.SendMessage(ctx, to, &waE2E.Message{Conversation: proto.String(text)},
		whatsmeow.SendRequestExtra{ID: types.MessageID(msgID)})
	return err
}

func (t *personaTransport) SendTyping(ctx context.Context, chatID string, on bool) error {
	cl := t.cli()
	if cl == nil || !cl.IsConnected() {
		return nil
	}
	to, err := parseJID(chatID)
	if err != nil {
		return err
	}
	state := types.ChatPresencePaused
	if on {
		state = types.ChatPresenceComposing
	}
	return cl.SendChatPresence(ctx, to, state, types.ChatPresenceMediaText)
}

func (t *personaTransport) PNForLID(lid string) (string, bool) {
	cl := t.cli()
	if cl == nil || cl.Store == nil || cl.Store.LIDs == nil {
		return "", false
	}
	jid, err := cl.Store.LIDs.GetPNForLID(context.Background(), types.NewJID(lid, types.HiddenUserServer))
	if err != nil || jid.IsEmpty() {
		return "", false
	}
	return jid.User, true
}

func (t *personaTransport) LIDForPN(pn string) (string, bool) {
	cl := t.cli()
	if cl == nil || cl.Store == nil || cl.Store.LIDs == nil {
		return "", false
	}
	jid, err := cl.Store.LIDs.GetLIDForPN(context.Background(), types.NewJID(pn, types.DefaultUserServer))
	if err != nil || jid.IsEmpty() {
		return "", false
	}
	return jid.User, true
}

func (c *WhatsAppNativeChannel) registerPersonaTransport() {
	c.personaTr = &personaTransport{c: c}
	persona.RegisterTransport("whatsapp", c.personaTr)
}

func (c *WhatsAppNativeChannel) unregisterPersonaTransport() {
	if c.personaTr != nil {
		persona.UnregisterTransport("whatsapp", c.personaTr)
	}
}

// isDirectChat is true only for one-to-one chats (phone-number or LID JIDs).
// Groups, broadcasts, status, newsletters and bots are never "direct".
func isDirectChat(j types.JID) bool {
	return j.Server == types.DefaultUserServer || j.Server == types.HiddenUserServer
}

// isIgnoredChat: status updates, broadcast lists, newsletters/channels and Meta
// AI bots are NEVER handled (no agent, no persona, no reply into them).
func isIgnoredChat(j types.JID) bool {
	return j.Server == types.BroadcastServer || j.Server == types.NewsletterServer || j.Server == types.BotServer ||
		j == types.StatusBroadcastJID
}

// isSelfJID reports whether chat is the owner's own "message yourself" chat
// (phone-number or LID form).
func isSelfJID(chat, selfPN, selfLID types.JID) bool {
	if chat.User == "" {
		return false
	}
	return (selfPN.User != "" && chat.User == selfPN.User) || (selfLID.User != "" && chat.User == selfLID.User)
}

func (c *WhatsAppNativeChannel) isSelfChat(chat types.JID) bool {
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if cl == nil || cl.Store == nil || cl.Store.ID == nil {
		return false
	}
	return isSelfJID(chat, *cl.Store.ID, cl.Store.LID)
}

// personaObserveOwn tells the persona engine about a message sent by the
// owner's own account (any device). It never changes the normal flow.
func (c *WhatsAppNativeChannel) personaObserveOwn(evt *events.Message, text string) {
	eng := persona.Get()
	if eng == nil || !evt.Info.IsFromMe {
		return
	}
	eng.HandleOwn(persona.OwnEvent{
		Channel:  "whatsapp",
		ChatID:   evt.Info.Chat.String(),
		Message:  evt.Info.ID,
		Text:     text,
		IsDirect: isDirectChat(evt.Info.Chat),
		IsSelf:   c.isSelfChat(evt.Info.Chat),
		At:       evt.Info.Timestamp,
	})
}

// personaStranger hands a message from a NOT-allowed sender to the persona
// engine. If the feature is off/unavailable the message is dropped exactly as
// before. isMedia is true for non-text messages.
func (c *WhatsAppNativeChannel) personaStranger(evt *events.Message, text string, isMedia bool) {
	eng := persona.Get()
	if eng == nil {
		return
	}
	if isMedia && !isMediaMessage(evt) {
		return // protocol/reaction/etc: not a user message
	}
	eng.HandleStranger(persona.Incoming{
		Channel:  "whatsapp",
		ChatID:   evt.Info.Chat.String(),
		SenderID: evt.Info.Chat.String(), // direct chat: the other party
		Message:  evt.Info.ID,
		Name:     strings.TrimSpace(evt.Info.PushName),
		Text:     text,
		IsMedia:  isMedia,
		IsDirect: isDirectChat(evt.Info.Chat) && !evt.Info.IsGroup,
		IsFromMe: evt.Info.IsFromMe,
		IsSelf:   c.isSelfChat(evt.Info.Chat),
		At:       evt.Info.Timestamp,
	})
}

func isMediaMessage(evt *events.Message) bool {
	m := evt.Message
	if m == nil {
		return false
	}
	return m.ImageMessage != nil || m.VideoMessage != nil || m.AudioMessage != nil ||
		m.DocumentMessage != nil || m.StickerMessage != nil || m.ContactMessage != nil ||
		m.LocationMessage != nil
}
