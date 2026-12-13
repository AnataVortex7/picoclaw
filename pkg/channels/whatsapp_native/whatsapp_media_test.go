//go:build whatsapp_native

package whatsapp

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestExtractWAMedia(t *testing.T) {
	cases := []struct {
		name     string
		msg      *waE2E.Message
		kind     string
		caption  string
		filename string
	}{
		{"text", &waE2E.Message{Conversation: proto.String("hi")}, "", "", ""},
		{"image", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg"), Caption: proto.String("look")}}, "image", "look", ""},
		{"video", &waE2E.Message{VideoMessage: &waE2E.VideoMessage{Mimetype: proto.String("video/mp4"), Caption: proto.String("clip")}}, "video", "clip", ""},
		{"voice", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(true), Mimetype: proto.String("audio/ogg; codecs=opus")}}, "voice", "", ""},
		{"audio", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{Mimetype: proto.String("audio/mpeg")}}, "audio", "", ""},
		{"doc", &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("bill.pdf"), Caption: proto.String("pay")}}, "document", "pay", "bill.pdf"},
		{"doc title only", &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Title: proto.String("notes")}}, "document", "", "notes"},
		{"sticker", &waE2E.Message{StickerMessage: &waE2E.StickerMessage{}}, "sticker", "", ""},
	}
	for _, c := range cases {
		m := extractWAMedia(c.msg)
		if c.kind == "" {
			if m != nil {
				t.Errorf("%s: unexpected media", c.name)
			}
			continue
		}
		if m == nil || m.kind != c.kind || m.caption != c.caption || m.filename != c.filename {
			t.Errorf("%s: got %+v", c.name, m)
		}
	}
	if extractWAMedia(nil) != nil {
		t.Error("nil message")
	}
}

func TestInboundTagsMatchTelegramMarkers(t *testing.T) {
	// "[voice]" / "[audio]" are the markers the speech-to-text step looks for.
	for kind, want := range map[string]string{"voice": "[voice]", "audio": "[audio]", "image": "[image: photo]", "video": "[video]", "document": "[file]", "sticker": "[sticker]"} {
		if got := inboundTag(&waMedia{kind: kind}); got != want {
			t.Errorf("%s -> %q want %q", kind, got, want)
		}
	}
}

func TestFileExtAndMime(t *testing.T) {
	cases := []struct{ mime, name, want string }{
		{"image/jpeg", "", ".jpg"}, {"audio/ogg; codecs=opus", "", ".ogg"}, {"video/mp4", "", ".mp4"},
		{"application/pdf", "", ".pdf"}, {"application/octet-stream", "report.XLSX", ".xlsx"},
		{"application/vnd.openxmlformats-officedocument.wordprocessingml.document", "", ".docx"},
	}
	for _, c := range cases {
		if got := waFileExt(c.mime, c.name); got != c.want {
			t.Errorf("%v -> %q want %q", c, got, c.want)
		}
	}
}

func TestOutboundKindFallsBackToDocument(t *testing.T) {
	const mb = 1 << 20
	cases := []struct {
		part, mime string
		size       int64
		want       string
	}{
		{"image", "image/png", mb, "image"},
		{"image", "application/pdf", mb, "document"}, // wrong type for an image
		{"image", "image/png", 20 * mb, "document"},  // too big for an inline photo
		{"video", "video/mp4", 5 * mb, "video"},
		{"video", "video/mp4", 30 * mb, "document"},
		{"audio", "audio/ogg", mb, "audio"},
		{"audio", "text/plain", mb, "document"},
		{"file", "application/pdf", mb, "document"},
		{"", "image/png", mb, "document"},
	}
	for _, c := range cases {
		if got := outboundKind(c.part, c.mime, c.size); got != c.want {
			t.Errorf("%+v -> %s", c, got)
		}
	}
}

func TestSniffMime(t *testing.T) {
	dir := t.TempDir()
	png := filepath.Join(dir, "x.bin")
	_ = os.WriteFile(png, []byte("\x89PNG\r\n\x1a\n0000000000"), 0o600)
	if got := sniffMime(png, ""); got != "image/png" {
		t.Errorf("sniff: %s", got)
	}
	pdf := filepath.Join(dir, "a.pdf")
	_ = os.WriteFile(pdf, []byte("%PDF-1.4"), 0o600)
	if got := sniffMime(pdf, ""); got != "application/pdf" {
		t.Errorf("ext: %s", got)
	}
	if got := sniffMime(pdf, "image/jpeg"); got != "image/jpeg" {
		t.Errorf("hint ignored: %s", got)
	}
}

func TestBuildMediaMessage(t *testing.T) {
	up := whatsmeow.UploadResponse{URL: "https://u", DirectPath: "/d", MediaKey: []byte{1}, FileEncSHA256: []byte{2}, FileSHA256: []byte{3}, FileLength: 42}
	img := buildMediaMessage("image", up, "image/png", "p.png", "cap")
	if img.ImageMessage == nil || img.ImageMessage.GetCaption() != "cap" || img.ImageMessage.GetFileLength() != 42 {
		t.Fatalf("image: %+v", img)
	}
	doc := buildMediaMessage("document", up, "application/pdf", "bill.pdf", "")
	d := doc.DocumentMessage
	if d == nil || d.GetFileName() != "bill.pdf" || d.Caption != nil {
		t.Fatalf("doc: %+v", doc)
	}
	voice := buildMediaMessage("audio", up, "audio/ogg", "v.ogg", "")
	if !voice.AudioMessage.GetPTT() || !strings.HasPrefix(voice.AudioMessage.GetMimetype(), "audio/ogg; codecs=opus") {
		t.Fatalf("voice note not flagged as PTT: %+v", voice.AudioMessage)
	}
	mp3 := buildMediaMessage("audio", up, "audio/mpeg", "s.mp3", "")
	if mp3.AudioMessage.GetPTT() {
		t.Fatal("mp3 must be sent as audio file, not as voice note")
	}
	if buildMediaMessage("video", up, "video/mp4", "v.mp4", "c").VideoMessage == nil {
		t.Fatal("video")
	}
}

func TestStatusBroadcastNewsletterAndBotsAreIgnored(t *testing.T) {
	ign := []types.JID{
		types.StatusBroadcastJID,
		types.NewJID("1234567890", types.BroadcastServer),
		types.NewJID("120363000000000000", types.NewsletterServer),
		types.NewJID("867051314767696", types.BotServer),
	}
	for _, j := range ign {
		if !isIgnoredChat(j) {
			t.Errorf("%v must be ignored", j)
		}
	}
	for _, j := range []types.JID{
		types.NewJID("919876543210", types.DefaultUserServer),
		types.NewJID("123456789012345", types.HiddenUserServer),
		types.NewJID("1203630000-1", types.GroupServer),
	} {
		if isIgnoredChat(j) {
			t.Errorf("%v must not be ignored here", j)
		}
	}
	// persona handles one-to-one chats only
	if isDirectChat(types.NewJID("1203630000-1", types.GroupServer)) || isDirectChat(types.StatusBroadcastJID) ||
		!isDirectChat(types.NewJID("919876543210", types.DefaultUserServer)) || !isDirectChat(types.NewJID("123", types.HiddenUserServer)) {
		t.Fatal("isDirectChat wrong")
	}
}

func TestSelfChatDetectionPNAndLID(t *testing.T) {
	pn := types.NewJID("919876543210", types.DefaultUserServer)
	lid := types.NewJID("123456789012345", types.HiddenUserServer)
	if !isSelfJID(types.NewJID("919876543210", types.DefaultUserServer), pn, lid) ||
		!isSelfJID(types.NewJID("123456789012345", types.HiddenUserServer), pn, lid) {
		t.Fatal("own chat not recognised")
	}
	if isSelfJID(types.NewJID("919811122233", types.DefaultUserServer), pn, lid) || isSelfJID(types.JID{}, pn, lid) ||
		isSelfJID(types.NewJID("919811122233", types.DefaultUserServer), types.JID{}, types.JID{}) {
		t.Fatal("other chat taken for the self chat")
	}
}

func TestRunOrderedKeepsOrderPerChatAndNeverBlocksTheCaller(t *testing.T) {
	c := &WhatsAppNativeChannel{}
	var mu sync.Mutex
	var order []string
	add := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }

	release := make(chan struct{})
	started := make(chan struct{})
	// a slow attachment download in chat A must not block the caller (whatsmeow's event loop)
	returned := make(chan struct{})
	go func() {
		c.runOrdered("A", true, func() { close(started); <-release; add("A-photo") })
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("runOrdered blocked the caller while the download was running")
	}
	<-started
	// the text that follows the photo in chat A must wait for it; chat B must not
	done := make(chan struct{})
	go func() { c.runOrdered("A", false, func() { add("A-text") }); close(done) }()
	c.runOrdered("B", false, func() { add("B-text") })
	mu.Lock()
	gotB := strings.Join(order, ",")
	mu.Unlock()
	if gotB != "B-text" {
		t.Fatalf("chat B was blocked or chat A ran early: %q", gotB)
	}
	close(release)
	<-done
	c.wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(order, ",") != "B-text,A-photo,A-text" {
		t.Fatalf("wrong order: %v", order)
	}
	c.inboundMu.Lock()
	defer c.inboundMu.Unlock()
	if len(c.inboundTails) != 0 {
		t.Fatalf("tails leaked: %v", c.inboundTails)
	}
}
