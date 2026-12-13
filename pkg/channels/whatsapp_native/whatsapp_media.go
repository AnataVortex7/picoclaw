//go:build whatsapp_native

package whatsapp

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/channels"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/media"
	"github.com/sipeed/picoclaw/pkg/persona"
)

const (
	// Streaming keeps RAM use flat, but the disk and the model still have limits.
	maxInboundMediaBytes  = 25 << 20
	maxOutboundMediaBytes = 64 << 20
	// WhatsApp shows bigger photos/videos/voice notes poorly or rejects them:
	// above this they are sent as documents.
	maxInlineMediaBytes = 16 << 20
)

// waMedia describes one attachment of an incoming WhatsApp message.
type waMedia struct {
	dl       whatsmeow.DownloadableMessage
	kind     string // image | video | voice | audio | document | sticker
	mime     string
	filename string
	caption  string
	size     uint64
}

// extractWAMedia returns the attachment of a message (nil for plain text).
func extractWAMedia(m *waE2E.Message) *waMedia {
	if m == nil {
		return nil
	}
	switch {
	case m.ImageMessage != nil:
		im := m.ImageMessage
		return &waMedia{dl: im, kind: "image", mime: im.GetMimetype(), caption: im.GetCaption(), size: im.GetFileLength()}
	case m.VideoMessage != nil:
		v := m.VideoMessage
		return &waMedia{dl: v, kind: "video", mime: v.GetMimetype(), caption: v.GetCaption(), size: v.GetFileLength()}
	case m.AudioMessage != nil:
		a := m.AudioMessage
		kind := "audio"
		if a.GetPTT() {
			kind = "voice"
		}
		return &waMedia{dl: a, kind: kind, mime: a.GetMimetype(), size: a.GetFileLength()}
	case m.DocumentMessage != nil:
		d := m.DocumentMessage
		name := d.GetFileName()
		if name == "" {
			name = d.GetTitle()
		}
		return &waMedia{dl: d, kind: "document", mime: d.GetMimetype(), filename: name, caption: d.GetCaption(), size: d.GetFileLength()}
	case m.StickerMessage != nil:
		s := m.StickerMessage
		return &waMedia{dl: s, kind: "sticker", mime: s.GetMimetype(), size: s.GetFileLength()}
	}
	return nil
}

var waExtByMime = map[string]string{
	"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp", "image/gif": ".gif",
	"video/mp4": ".mp4", "video/3gpp": ".3gp", "video/quicktime": ".mov", "video/webm": ".webm",
	"audio/ogg": ".ogg", "audio/mpeg": ".mp3", "audio/mp4": ".m4a", "audio/aac": ".aac", "audio/wav": ".wav",
	"application/pdf": ".pdf", "text/plain": ".txt", "text/csv": ".csv", "application/zip": ".zip",
	"application/msword": ".doc",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   ".docx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
}

func baseMime(m string) string {
	m = strings.ToLower(strings.TrimSpace(m))
	if i := strings.Index(m, ";"); i >= 0 {
		m = strings.TrimSpace(m[:i])
	}
	return m
}

// waFileExt picks a file extension from the file name, then the MIME type.
func waFileExt(mimeType, filename string) string {
	if ext := strings.ToLower(filepath.Ext(filename)); ext != "" && len(ext) <= 8 {
		return ext
	}
	if ext, ok := waExtByMime[baseMime(mimeType)]; ok {
		return ext
	}
	if exts, _ := mime.ExtensionsByType(baseMime(mimeType)); len(exts) > 0 {
		return exts[0]
	}
	return ""
}

// inboundTag is the marker added to the message text (same markers as Telegram,
// so voice notes are picked up by the speech-to-text step).
func inboundTag(m *waMedia) string {
	switch m.kind {
	case "image":
		return "[image: photo]"
	case "video":
		return "[video]"
	case "voice":
		return "[voice]"
	case "audio":
		return "[audio]"
	case "sticker":
		return "[sticker]"
	}
	return "[file]"
}

// downloadWAMedia streams an attachment to a temp file (no full-file buffer in RAM).
func (c *WhatsAppNativeChannel) downloadWAMedia(ctx context.Context, m *waMedia) (string, error) {
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil || !client.IsConnected() {
		return "", fmt.Errorf("not connected")
	}
	if m.size > maxInboundMediaBytes {
		return "", fmt.Errorf("file is %d MB, limit is %d MB", m.size>>20, maxInboundMediaBytes>>20)
	}
	dir := media.TempDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "wa-*"+waFileExt(m.mime, m.filename))
	if err != nil {
		return "", err
	}
	name := f.Name()
	dctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := client.DownloadToFile(dctx, m.dl, f); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	if st, err := f.Stat(); err == nil && st.Size() > maxInboundMediaBytes {
		f.Close()
		os.Remove(name)
		return "", fmt.Errorf("file too large")
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// collectInboundMedia downloads the attachment of an ALLOWED sender's message,
// registers it in the media store and returns the content tag and the refs.
func (c *WhatsAppNativeChannel) collectInboundMedia(ctx context.Context, evt *events.Message, chatID string, m *waMedia) (tag string, refs []string) {
	tag = inboundTag(m)
	if m.kind == "sticker" {
		return tag, nil // stickers are noise for the model; tag only
	}
	label := m.filename
	path, err := c.downloadWAMedia(ctx, m)
	if err != nil {
		logger.WarnCF("whatsapp", "could not download media", map[string]any{"kind": m.kind, "error": err.Error()})
		return fmt.Sprintf("[%s: could not be downloaded: %s]", m.kind, err.Error()), nil
	}
	if label == "" {
		label = m.kind + waFileExt(m.mime, "")
	}
	if m.kind == "document" && m.filename != "" {
		tag = "[file: " + m.filename + "]"
	}
	ref := path
	if store := c.GetMediaStore(); store != nil {
		scope := channels.BuildMediaScope("whatsapp", chatID, evt.Info.ID)
		if r, err := store.Store(path, media.MediaMeta{
			Filename: label, ContentType: baseMime(m.mime), Source: "whatsapp", CleanupPolicy: media.CleanupPolicyDeleteOnCleanup,
		}, scope); err == nil {
			ref = r
		}
	}
	return tag, []string{ref}
}

// sendWA sends one message with a pre-generated id that is registered as "sent
// by the bot" BEFORE sending, so its echo (an IsFromMe event) is never taken
// for something the owner typed.
func sendWA(ctx context.Context, client *whatsmeow.Client, to types.JID, msg *waE2E.Message) (string, error) {
	id := string(client.GenerateMessageID())
	persona.MarkBotSent(id)
	_, err := client.SendMessage(ctx, to, msg, whatsmeow.SendRequestExtra{ID: types.MessageID(id)})
	return id, err
}

// outboundKind decides how a part is sent. Unsupported/oversized media falls
// back to a document so nothing is silently lost.
func outboundKind(partType, mimeType string, size int64) string {
	m := baseMime(mimeType)
	inline := size <= maxInlineMediaBytes
	switch partType {
	case "image":
		if strings.HasPrefix(m, "image/") && inline {
			return "image"
		}
	case "video":
		if strings.HasPrefix(m, "video/") && inline {
			return "video"
		}
	case "audio":
		if strings.HasPrefix(m, "audio/") && inline {
			return "audio"
		}
	}
	return "document"
}

func sniffMime(path string, hint string) string {
	if baseMime(hint) != "" && baseMime(hint) != "application/octet-stream" {
		return baseMime(hint)
	}
	if t := baseMime(mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))); t != "" && t != "application/octet-stream" {
		return t
	}
	f, err := os.Open(path)
	if err != nil {
		return "application/octet-stream"
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, _ := io.ReadFull(f, buf)
	return baseMime(http.DetectContentType(buf[:n]))
}

func buildMediaMessage(kind string, up whatsmeow.UploadResponse, mimeType, filename, caption string) *waE2E.Message {
	common := func() (*string, *string, []byte, []byte, []byte, *uint64) {
		return proto.String(up.URL), proto.String(up.DirectPath), up.MediaKey, up.FileEncSHA256, up.FileSHA256, proto.Uint64(up.FileLength)
	}
	url, dp, key, enc, sha, ln := common()
	switch kind {
	case "image":
		return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			URL: url, DirectPath: dp, MediaKey: key, FileEncSHA256: enc, FileSHA256: sha, FileLength: ln,
			Mimetype: proto.String(mimeType), Caption: optString(caption)}}
	case "video":
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			URL: url, DirectPath: dp, MediaKey: key, FileEncSHA256: enc, FileSHA256: sha, FileLength: ln,
			Mimetype: proto.String(mimeType), Caption: optString(caption)}}
	case "audio":
		mt := mimeType
		ptt := strings.HasPrefix(baseMime(mimeType), "audio/ogg")
		if ptt {
			mt = "audio/ogg; codecs=opus" // WhatsApp voice-note format
		}
		return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
			URL: url, DirectPath: dp, MediaKey: key, FileEncSHA256: enc, FileSHA256: sha, FileLength: ln,
			Mimetype: proto.String(mt), PTT: proto.Bool(ptt)}}
	}
	return &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
		URL: url, DirectPath: dp, MediaKey: key, FileEncSHA256: enc, FileSHA256: sha, FileLength: ln,
		Mimetype: proto.String(mimeType), FileName: proto.String(filename), Title: proto.String(filename),
		Caption: optString(caption)}}
}

func optString(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return proto.String(s)
}

func waMediaType(kind string) whatsmeow.MediaType {
	switch kind {
	case "image":
		return whatsmeow.MediaImage
	case "video":
		return whatsmeow.MediaVideo
	case "audio":
		return whatsmeow.MediaAudio
	}
	return whatsmeow.MediaDocument
}

// SendMedia implements channels.MediaSender: images, videos, audio/voice notes
// and documents (what the agent's send_file/image tools produce).
func (c *WhatsAppNativeChannel) SendMedia(ctx context.Context, msg bus.OutboundMediaMessage) ([]string, error) {
	if !c.IsRunning() {
		return nil, channels.ErrNotRunning
	}
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil || !client.IsConnected() {
		return nil, fmt.Errorf("whatsapp connection not established: %w", channels.ErrTemporary)
	}
	if client.Store.ID == nil {
		return nil, fmt.Errorf("whatsapp not yet paired (QR login pending): %w", channels.ErrTemporary)
	}
	store := c.GetMediaStore()
	if store == nil {
		return nil, fmt.Errorf("no media store available: %w", channels.ErrSendFailed)
	}
	to, err := parseJID(msg.ChatID)
	if err != nil {
		return nil, fmt.Errorf("invalid chat id %q: %w", msg.ChatID, channels.ErrSendFailed)
	}

	var ids []string
	for _, part := range msg.Parts {
		path, meta, err := store.ResolveWithMeta(part.Ref)
		if err != nil {
			logger.ErrorCF("whatsapp", "failed to resolve media ref", map[string]any{"ref": part.Ref, "error": err.Error()})
			continue
		}
		st, err := os.Stat(path)
		if err != nil || st.IsDir() {
			logger.ErrorCF("whatsapp", "media file not readable", map[string]any{"path": path})
			continue
		}
		if st.Size() > maxOutboundMediaBytes {
			logger.WarnCF("whatsapp", "media too large to send", map[string]any{"bytes": st.Size()})
			id, _ := sendWA(ctx, client, to, &waE2E.Message{Conversation: proto.String(
				fmt.Sprintf("(File too large to send: %d MB, limit %d MB)", st.Size()>>20, maxOutboundMediaBytes>>20))})
			if id != "" {
				ids = append(ids, id)
			}
			continue
		}
		hint := part.ContentType
		if hint == "" {
			hint = meta.ContentType
		}
		mt := sniffMime(path, hint)
		kind := outboundKind(part.Type, mt, st.Size())
		name := part.Filename
		if name == "" {
			name = meta.Filename
		}
		if name == "" {
			name = filepath.Base(path)
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		uctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		up, uerr := client.UploadReader(uctx, f, nil, waMediaType(kind))
		cancel()
		f.Close()
		if uerr != nil {
			logger.ErrorCF("whatsapp", "media upload failed", map[string]any{"kind": kind, "error": uerr.Error()})
			return ids, fmt.Errorf("whatsapp upload: %w", channels.ErrTemporary)
		}
		caption := part.Caption
		wm := buildMediaMessage(kind, up, mt, name, caption)
		id, serr := sendWA(ctx, client, to, wm)
		if serr != nil {
			return ids, fmt.Errorf("whatsapp send media: %w", channels.ErrTemporary)
		}
		ids = append(ids, id)
		if kind == "audio" && strings.TrimSpace(caption) != "" { // audio has no caption field
			if tid, terr := sendWA(ctx, client, to, &waE2E.Message{Conversation: proto.String(caption)}); terr == nil {
				ids = append(ids, tid)
			}
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("whatsapp: nothing could be sent: %w", channels.ErrSendFailed)
	}
	return ids, nil
}

// inboundTail is the last queued delivery of one chat.
type inboundTail struct{ done chan struct{} }

// runOrdered delivers one inbound message. Plain text with nothing in flight for
// the chat runs inline (as before). A message with an attachment runs in the
// background, and every later message of that chat waits for it, so the agent
// still sees "photo, then question" in the right order. Other chats never wait.
func (c *WhatsAppNativeChannel) runOrdered(chatID string, async bool, fn func()) {
	c.inboundMu.Lock()
	prev := c.inboundTails[chatID]
	if prev == nil && !async {
		c.inboundMu.Unlock()
		fn()
		return
	}
	if c.inboundTails == nil {
		c.inboundTails = map[string]*inboundTail{}
	}
	cur := &inboundTail{done: make(chan struct{})}
	c.inboundTails[chatID] = cur
	c.inboundMu.Unlock()

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer func() {
			close(cur.done)
			c.inboundMu.Lock()
			if c.inboundTails[chatID] == cur {
				delete(c.inboundTails, chatID)
			}
			c.inboundMu.Unlock()
		}()
		if prev != nil {
			<-prev.done
		}
		fn()
	}()
}
