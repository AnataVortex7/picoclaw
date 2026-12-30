//go:build whatsapp_native

package whatsapp

import (
	"context"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/identity"
)

const (
	botSentTTL        = 15 * time.Minute
	botSentMaxEntries = 2048
)

// botSentTracker remembers message IDs sent by the bot itself so their
// IsFromMe echoes from WhatsApp are ignored and never re-trigger the agent.
type botSentTracker struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (b *botSentTracker) mark(id string) {
	if id == "" {
		return
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.seen == nil {
		b.seen = make(map[string]time.Time)
	}
	if len(b.seen) >= botSentMaxEntries {
		for k, ts := range b.seen {
			if now.Sub(ts) > botSentTTL {
				delete(b.seen, k)
			}
		}
		if len(b.seen) >= botSentMaxEntries {
			// Evict oldest half if still full under burst load.
			for k := range b.seen {
				delete(b.seen, k)
				if len(b.seen) < botSentMaxEntries/2 {
					break
				}
			}
		}
	}
	b.seen[id] = now
}

func (b *botSentTracker) has(id string) bool {
	if id == "" {
		return false
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	ts, ok := b.seen[id]
	if !ok {
		return false
	}
	if now.Sub(ts) > botSentTTL {
		delete(b.seen, id)
		return false
	}
	return true
}

// lidMapper maps WhatsApp phone numbers <-> LIDs using the whatsmeow store.
type lidMapper interface {
	PNForLID(lid string) (string, bool)
	LIDForPN(pn string) (string, bool)
}

type clientLIDMapper struct {
	c *WhatsAppNativeChannel
}

func (m clientLIDMapper) cli() *whatsmeow.Client {
	m.c.mu.Lock()
	defer m.c.mu.Unlock()
	return m.c.client
}

func (m clientLIDMapper) PNForLID(lid string) (string, bool) {
	cl := m.cli()
	if cl == nil || cl.Store == nil || cl.Store.LIDs == nil {
		return "", false
	}
	jid, err := cl.Store.LIDs.GetPNForLID(context.Background(), types.NewJID(lid, types.HiddenUserServer))
	if err != nil || jid.IsEmpty() {
		return "", false
	}
	return jid.User, true
}

func (m clientLIDMapper) LIDForPN(pn string) (string, bool) {
	cl := m.cli()
	if cl == nil || cl.Store == nil || cl.Store.LIDs == nil {
		return "", false
	}
	jid, err := cl.Store.LIDs.GetLIDForPN(context.Background(), types.NewJID(pn, types.DefaultUserServer))
	if err != nil || jid.IsEmpty() {
		return "", false
	}
	return jid.User, true
}

// isDirectChat is true only for one-to-one chats (phone-number or LID JIDs).
// Groups, broadcasts, status, newsletters and bots are never "direct".
func isDirectChat(j types.JID) bool {
	return j.Server == types.DefaultUserServer || j.Server == types.HiddenUserServer
}

// isIgnoredChat: status updates, broadcast lists, newsletters/channels and Meta
// AI bots are NEVER handled (no agent, no reply into them).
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

// resolver returns the phone-number <-> LID mapper (a test can override it).
func (c *WhatsAppNativeChannel) resolver() lidMapper {
	if c.lidResolver != nil {
		return c.lidResolver
	}
	return clientLIDMapper{c: c}
}

// allowedSender checks allow_from across:
//  1. the sender as received,
//  2. the device-stripped JID (ToNonAD: "919876543210:15@s.whatsapp.net" -> "919876543210@s.whatsapp.net"),
//  3. WhatsApp's event SenderAlt JID (often carries the PN when Sender is a @lid, or vice versa),
//  4. the whatsmeow LID <-> PN store mapping.
// It returns the SenderInfo form that matched, which must be passed on (BaseChannel re-checks allow_from).
func (c *WhatsAppNativeChannel) allowedSender(sender bus.SenderInfo, jid, altJID types.JID) (bus.SenderInfo, bool) {
	if c.IsAllowedSender(sender) {
		return sender, true
	}
	tryJID := func(candidate types.JID) (bus.SenderInfo, bool) {
		candidate = candidate.ToNonAD()
		if candidate.IsEmpty() {
			return sender, false
		}
		cand := sender
		cand.PlatformID = candidate.String()
		cand.CanonicalID = identity.BuildCanonicalID("whatsapp", candidate.String())
		if c.IsAllowedSender(cand) {
			return cand, true
		}
		return sender, false
	}

	baseJID := jid.ToNonAD()
	if matched, ok := tryJID(baseJID); ok {
		return matched, true
	}
	if !altJID.IsEmpty() {
		if matched, ok := tryJID(altJID); ok {
			return matched, true
		}
	}

	r := c.resolver()
	var mapped types.JID
	switch baseJID.Server {
	case types.HiddenUserServer:
		if pn, ok := r.PNForLID(baseJID.User); ok {
			mapped = types.NewJID(pn, types.DefaultUserServer)
		}
	case types.DefaultUserServer:
		if lid, ok := r.LIDForPN(baseJID.User); ok {
			mapped = types.NewJID(lid, types.HiddenUserServer)
		}
	}
	if matched, ok := tryJID(mapped); ok {
		return matched, true
	}
	return sender, false
}
