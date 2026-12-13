//go:build whatsapp_native

package whatsapp

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/channels"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/persona"
)

type harnessWA struct {
	ch  *WhatsAppNativeChannel
	bus *bus.MessageBus
}

func newWA(t *testing.T, allow []string) *harnessWA {
	t.Helper()
	mb := bus.NewMessageBus()
	self := types.NewJID("919000000000", types.DefaultUserServer)
	ch := &WhatsAppNativeChannel{
		BaseChannel: channels.NewBaseChannel("whatsapp_native", config.WhatsAppSettings{}, mb, allow),
		runCtx:      context.Background(),
		client:      &whatsmeow.Client{Store: &store.Device{ID: &self}},
	}
	persona.SetForTest(nil)
	t.Cleanup(func() { persona.SetForTest(nil); ch.wg.Wait() })
	return &harnessWA{ch: ch, bus: mb}
}

func (h *harnessWA) next(t *testing.T) (bus.InboundMessage, bool) {
	t.Helper()
	select {
	case m := <-h.bus.InboundChan():
		return m, true
	case <-time.After(700 * time.Millisecond):
		return bus.InboundMessage{}, false
	}
}

func msgEvt(chat, sender types.JID, id string, fromMe bool, m *waE2E.Message) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: fromMe, IsGroup: chat.Server == types.GroupServer},
			ID:            id, PushName: "Tester", Timestamp: time.Now(),
		},
		Message: m,
	}
}

func pn(n string) types.JID { return types.NewJID(n, types.DefaultUserServer) }

func text(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }

func img(caption string) *waE2E.Message {
	im := &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg"), FileLength: proto.Uint64(1000)}
	if caption != "" {
		im.Caption = proto.String(caption)
	}
	return &waE2E.Message{ImageMessage: im}
}

func TestE2E_AllowedImageReachesTheAgentWithItsTagAndCaption(t *testing.T) {
	h := newWA(t, []string{"1001@s.whatsapp.net"})
	// no live connection in a unit test, so the download fails: the agent must STILL be told an image arrived
	h.ch.handleIncoming(msgEvt(pn("1001"), pn("1001"), "i1", false, img("ha bgh")))
	m, ok := h.next(t)
	if !ok {
		t.Fatal("the image message never reached the agent (silently dropped)")
	}
	if !strings.Contains(m.Content, "ha bgh") || !strings.Contains(m.Content, "[image") {
		t.Fatalf("agent got %q", m.Content)
	}
	// an image without a caption is not dropped either
	h.ch.handleIncoming(msgEvt(pn("1001"), pn("1001"), "i2", false, img("")))
	m, ok = h.next(t)
	if !ok || !strings.Contains(m.Content, "[image") {
		t.Fatalf("caption-less image: %q %v", m.Content, ok)
	}
}

func TestE2E_PhotoThenQuestionArriveInOrder_AndSlowDownloadsDoNotBlock(t *testing.T) {
	h := newWA(t, []string{"1001@s.whatsapp.net"})
	start := time.Now()
	h.ch.handleIncoming(msgEvt(pn("1001"), pn("1001"), "p1", false, img("")))
	h.ch.handleIncoming(msgEvt(pn("1001"), pn("1001"), "p2", false, text("ha kay ahe?")))
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("handleIncoming blocked the event loop")
	}
	a, ok1 := h.next(t)
	b, ok2 := h.next(t)
	if !ok1 || !ok2 || !strings.Contains(a.Content, "[image") || b.Content != "ha kay ahe?" {
		t.Fatalf("order/loss problem: %q %q", a.Content, b.Content)
	}
}

func TestE2E_StrangerImageIsNeverDownloadedOrForwarded(t *testing.T) {
	h := newWA(t, []string{"1001@s.whatsapp.net"})
	h.ch.handleIncoming(msgEvt(pn("2002"), pn("2002"), "s1", false, img("hi")))
	h.ch.handleIncoming(msgEvt(pn("2002"), pn("2002"), "s2", false, text("hello")))
	if m, ok := h.next(t); ok {
		t.Fatalf("a stranger's message reached the full agent: %+v", m)
	}
}

func TestE2E_StatusBroadcastNewsletterAndBotsAreDropped(t *testing.T) {
	h := newWA(t, []string{"1001@s.whatsapp.net"})
	for i, chat := range []types.JID{types.StatusBroadcastJID, types.NewJID("1", types.BroadcastServer),
		types.NewJID("120363", types.NewsletterServer), types.NewJID("8670", types.BotServer)} {
		h.ch.handleIncoming(msgEvt(chat, pn("1001"), "x"+string(rune('a'+i)), false, text("status post")))
	}
	if m, ok := h.next(t); ok {
		t.Fatalf("status/broadcast/newsletter/bot reached the agent: %+v", m)
	}
}

func TestE2E_GroupsFollowTheOwnerSwitch(t *testing.T) {
	h := newWA(t, []string{"1001@s.whatsapp.net"})
	grp := types.NewJID("1203630000-1", types.GroupServer)
	h.ch.handleIncoming(msgEvt(grp, pn("1001"), "g1", false, text("hello group")))
	if _, ok := h.next(t); !ok {
		t.Fatal("default behaviour for allowed senders in groups must be unchanged")
	}
	eng, err := persona.Init(persona.InitOptions{Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_ = eng.Settings().Update(func(s *persona.Settings) { s.IgnoreGroups = true })
	h.ch.handleIncoming(msgEvt(grp, pn("1001"), "g2", false, text("hello group")))
	if m, ok := h.next(t); ok {
		t.Fatalf("ignore_groups did not drop the group message: %+v", m)
	}
}

func TestE2E_PersonaReceivesStrangersTextAndNotSelfChatOrOwnMessages(t *testing.T) {
	h := newWA(t, []string{"919000000000@s.whatsapp.net", "1001@s.whatsapp.net"}) // the owner's own number is allowed too
	eng, err := persona.Init(persona.InitOptions{Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_ = eng.SetEnabled(true)
	_ = eng.Settings().Update(func(s *persona.Settings) { s.DelaySeconds = 3600 })

	// 1. a stranger writes: nothing for the agent, one chat waiting in the persona
	h.ch.handleIncoming(msgEvt(pn("2002"), pn("2002"), "st1", false, text("hello")))
	if m, ok := h.next(t); ok {
		t.Fatalf("stranger reached the full agent: %+v", m)
	}
	if !strings.Contains(eng.Status(), "Waiting to reply: 1 chat(s)") {
		t.Fatalf("persona did not get the stranger's message:\n%s", eng.Status())
	}
	// 2. the owner answers that stranger from the phone: must NOT reach the agent
	//    (own number is in allow_from!), and the persona must cancel its reply
	h.ch.handleIncoming(msgEvt(pn("2002"), pn("919000000000"), "own1", true, text("hi, mi bolto")))
	if m, ok := h.next(t); ok {
		t.Fatalf("the owner's own message to someone else reached the full agent: %+v", m)
	}
	if !strings.Contains(eng.Status(), "Waiting to reply: 0 chat(s)") {
		t.Fatalf("owner reply did not cancel the AI reply:\n%s", eng.Status())
	}
	// 3. the self-chat (talking to the agent) still works
	h.ch.handleIncoming(msgEvt(pn("919000000000"), pn("919000000000"), "me1", true, text("remind me tomorrow")))
	m, ok := h.next(t)
	if !ok || m.Content != "remind me tomorrow" {
		t.Fatalf("self-chat message lost: %+v %v", m, ok)
	}
	// 4. the self-chat is never a stranger and never pauses anything
	if strings.Contains(eng.Status(), "paused chats: 2") {
		t.Fatalf("self chat created a pause:\n%s", eng.Status())
	}
	// 5. messages the bot itself sent are ignored (no loop)
	persona.MarkBotSent("BOTMSG1")
	h.ch.handleIncoming(msgEvt(pn("919000000000"), pn("919000000000"), "BOTMSG1", true, text("reply by the bot")))
	if m, ok := h.next(t); ok {
		t.Fatalf("the bot reacted to its own message: %+v", m)
	}
}

func TestE2E_PersonaOffKeepsTheOldBehaviourForOwnMessages(t *testing.T) {
	h := newWA(t, []string{"919000000000@s.whatsapp.net"})
	if _, err := persona.Init(persona.InitOptions{Workspace: t.TempDir()}); err != nil { // initialised but OFF
		t.Fatal(err)
	}
	h.ch.handleIncoming(msgEvt(pn("2002"), pn("919000000000"), "own1", true, text("hi")))
	if _, ok := h.next(t); !ok {
		t.Fatal("with the persona off, behaviour must be exactly as before")
	}
}

type fakeLID struct{ pn2lid, lid2pn map[string]string }

func (f fakeLID) PNForLID(l string) (string, bool) { v, ok := f.lid2pn[l]; return v, ok }
func (f fakeLID) LIDForPN(p string) (string, bool) { v, ok := f.pn2lid[p]; return v, ok }

func TestE2E_AllowedPersonArrivingAsLIDIsNotAStranger(t *testing.T) {
	h := newWA(t, []string{"1001@s.whatsapp.net"}) // allowed by phone number
	h.ch.lidResolver = fakeLID{lid2pn: map[string]string{"555000111222333": "1001"}, pn2lid: map[string]string{"1001": "555000111222333"}}
	eng, err := persona.Init(persona.InitOptions{Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_ = eng.SetEnabled(true)
	_ = eng.Settings().Update(func(s *persona.Settings) { s.DelaySeconds = 3600 })

	lid := types.NewJID("555000111222333", types.HiddenUserServer)
	h.ch.handleIncoming(msgEvt(lid, lid, "l1", false, text("hello from my allowed friend")))
	m, ok := h.next(t)
	if !ok || m.Content != "hello from my allowed friend" {
		t.Fatalf("an allowed person arriving as a LID was dropped: %+v %v", m, ok)
	}
	if !strings.Contains(eng.Status(), "Waiting to reply: 0 chat(s)") {
		t.Fatalf("an allowed person was queued for an AI reply:\n%s", eng.Status())
	}
	// a LID that maps to nobody allowed is a real stranger: persona only
	other := types.NewJID("999888777666555", types.HiddenUserServer)
	h.ch.handleIncoming(msgEvt(other, other, "l2", false, text("who am i")))
	if m, ok := h.next(t); ok {
		t.Fatalf("stranger LID reached the full agent: %+v", m)
	}
	if !strings.Contains(eng.Status(), "Waiting to reply: 1 chat(s)") {
		t.Fatalf("stranger LID not handled by the persona:\n%s", eng.Status())
	}
}
