//go:build whatsapp_native

// PicoClaw - Ultra-lightweight personal AI agent
// License: MIT
//
// Copyright (c) 2026 PicoClaw contributors

package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/channels"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/identity"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/utils"
)

const (
	sqliteDriver   = "sqlite"
	whatsappDBName = "store.db"

	reconnectInitial    = 5 * time.Second
	reconnectMax        = 5 * time.Minute
	reconnectMultiplier = 2.0

	// Tighter whatsmeow websocket keepalive settings to detect half-open
	// ("zombie") connections quickly instead of stalling for minutes.
	waKeepAliveIntervalMin      = 15 * time.Second
	waKeepAliveIntervalMax      = 25 * time.Second
	waKeepAliveResponseDeadline = 10 * time.Second
	waKeepAliveMaxFailTime      = 45 * time.Second

	// Consecutive KeepAliveTimeout events before forcing Disconnect() + Connect().
	keepAliveTimeoutThreshold = 2

	// Periodic health-check watchdog settings.
	healthCheckInterval       = 1 * time.Minute
	defaultHealthIdleTimeout  = 8 * time.Minute
	healthProbeTimeout        = 15 * time.Second
	forceDisconnectPauseDelay = 500 * time.Millisecond
)

var keepAliveConfigOnce sync.Once

func configureWhatsMeowKeepAlive() {
	keepAliveConfigOnce.Do(func() {
		whatsmeow.KeepAliveIntervalMin = waKeepAliveIntervalMin
		whatsmeow.KeepAliveIntervalMax = waKeepAliveIntervalMax
		whatsmeow.KeepAliveResponseDeadline = waKeepAliveResponseDeadline
		whatsmeow.KeepAliveMaxFailTime = waKeepAliveMaxFailTime
	})
}

func parseHealthIdleTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WHATSAPP_HEALTH_IDLE_TIMEOUT"))
	if raw == "" {
		return defaultHealthIdleTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < time.Minute {
		return defaultHealthIdleTimeout
	}
	return d
}

// WhatsAppNativeChannel implements the WhatsApp channel using whatsmeow (in-process, no external bridge).
type WhatsAppNativeChannel struct {
	*channels.BaseChannel
	config            *config.WhatsAppSettings
	storePath         string
	client            *whatsmeow.Client
	container         *sqlstore.Container
	botSent           botSentTracker
	inboundMu         sync.Mutex
	inboundTails      map[string]*inboundTail
	lidResolver       lidMapper // optional override (tests)
	mu                sync.Mutex
	runCtx            context.Context
	runCancel         context.CancelFunc
	reconnectMu       sync.Mutex
	reconnecting      bool
	stopping          atomic.Bool    // set once Stop begins; prevents new wg.Add calls
	wg                sync.WaitGroup // tracks background goroutines (QR handler, reconnect, health check)
	lastActivity      atomic.Int64   // unix nanos of last server/system event or successful send
	healthIdleTimeout time.Duration
}

// NewWhatsAppNativeChannel creates a WhatsApp channel that uses whatsmeow for connection.
// storePath is the directory for the SQLite session store (e.g. workspace/whatsapp).
func NewWhatsAppNativeChannel(
	bc *config.Channel,
	name string,
	cfg *config.WhatsAppSettings,
	bus *bus.MessageBus,
	storePath string,
) (channels.Channel, error) {
	base := channels.NewBaseChannel(name, cfg, bus, bc.AllowFrom, channels.WithMaxMessageLength(65536))
	if storePath == "" {
		storePath = "whatsapp"
	}
	c := &WhatsAppNativeChannel{
		BaseChannel:       base,
		config:            cfg,
		storePath:         storePath,
		healthIdleTimeout: parseHealthIdleTimeout(),
	}
	return c, nil
}

func (c *WhatsAppNativeChannel) touchActivity() {
	c.lastActivity.Store(time.Now().UnixNano())
}

func (c *WhatsAppNativeChannel) lastActivityTime() time.Time {
	ns := c.lastActivity.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func (c *WhatsAppNativeChannel) Start(ctx context.Context) error {
	logger.InfoCF("whatsapp", "Starting WhatsApp native channel (whatsmeow)", map[string]any{"store": c.storePath})

	configureWhatsMeowKeepAlive()

	// Reset lifecycle state from any previous Stop() so a restarted channel
	// behaves correctly.  Use reconnectMu to be consistent with eventHandler
	// and Stop() which coordinate under the same lock.
	c.reconnectMu.Lock()
	c.stopping.Store(false)
	c.reconnecting = false
	c.reconnectMu.Unlock()

	if err := os.MkdirAll(c.storePath, 0o700); err != nil {
		return fmt.Errorf("create session store dir: %w", err)
	}

	dbPath := filepath.Join(c.storePath, whatsappDBName)
	connStr := "file:" + dbPath + "?_foreign_keys=on"

	db, err := sql.Open(sqliteDriver, connStr)
	if err != nil {
		return fmt.Errorf("open whatsapp store: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err = db.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		_ = db.Close()
		return fmt.Errorf("enable foreign keys: %w", err)
	}
	_, _ = db.ExecContext(ctx, "PRAGMA busy_timeout = 5000")
	_, _ = db.ExecContext(ctx, "PRAGMA journal_mode = WAL")

	waLevel := strings.ToUpper(strings.TrimSpace(os.Getenv("WHATSAPP_LOG_LEVEL")))
	if waLevel == "" {
		waLevel = "INFO" // connection lifecycle lines make "no QR" debuggable; set WHATSAPP_LOG_LEVEL=WARN to silence
	}
	waLogger := waLog.Stdout("WhatsApp", waLevel, true)
	container := sqlstore.NewWithDB(db, sqliteDriver, waLogger)
	if err = container.Upgrade(ctx); err != nil {
		_ = db.Close()
		return fmt.Errorf("open whatsapp store: %w", err)
	}

	deviceStore, err := container.GetFirstDevice(ctx)
	if err != nil {
		_ = container.Close()
		return fmt.Errorf("get device store: %w", err)
	}

	// WhatsApp rejects outdated client versions ("Client outdated (405)"); the version baked into this whatsmeow
	// release is old. Priority: WHATSAPP_CLIENT_VERSION env > version file written by hermes (wa_version.py, < 24h old)
	// > latest from web.whatsapp.com > built-in fallback.
	logger.WarnCF("whatsapp", "WhatsApp channel starting", map[string]any{"store": c.storePath, "linked": deviceStore.ID != nil})
	setWhatsAppClientVersion(ctx)

	client := whatsmeow.NewClient(deviceStore, waLogger)
	// Disable whatsmeow's internal auto-reconnect so it does not race with
	// reconnectWithBackoff() and trigger "websocket is already connected".
	client.EnableAutoReconnect = false

	// Create runCtx/runCancel BEFORE registering event handler and starting
	// goroutines so that Stop() can cancel them at any time, including during
	// the QR-login flow.
	c.runCtx, c.runCancel = context.WithCancel(ctx)
	c.touchActivity()

	client.AddEventHandler(c.eventHandler)

	c.mu.Lock()
	c.container = container
	c.client = client
	c.mu.Unlock()

	// cleanupOnError clears struct references and releases resources when
	// Start() fails after fields are already assigned.  This prevents
	// Stop() from operating on stale references (double-close, disconnect
	// of a partially-initialized client, or stray event handler callbacks).
	startOK := false
	defer func() {
		if startOK {
			return
		}
		c.runCancel()
		client.Disconnect()
		c.mu.Lock()
		c.client = nil
		c.container = nil
		c.mu.Unlock()
		_ = container.Close()
	}()

	if client.Store.ID == nil {
		qrChan, err := client.GetQRChannel(c.runCtx)
		if err != nil {
			return fmt.Errorf("get QR channel: %w", err)
		}
		if err := client.Connect(); err != nil {
			return fmt.Errorf("connect: %w", err)
		}
		// Handle QR events in a background goroutine so Start() returns
		// promptly.  The goroutine is tracked via c.wg and respects
		// c.runCtx for cancellation.
		// Guard wg.Add with reconnectMu + stopping check (same protocol
		// as eventHandler) so a concurrent Stop() cannot enter wg.Wait()
		// while we call wg.Add(1).
		c.reconnectMu.Lock()
		if c.stopping.Load() {
			c.reconnectMu.Unlock()
			return fmt.Errorf("channel stopped during QR setup")
		}
		c.wg.Add(1)
		c.reconnectMu.Unlock()
		go func() {
			defer c.wg.Done()
			qrCount := 0
			watchdog := time.NewTimer(45 * time.Second)
			defer watchdog.Stop()
			for {
				select {
				case <-watchdog.C:
					if qrCount == 0 {
						logger.WarnCF("whatsapp", "no QR code after 45s", map[string]any{
							"connected": client.IsConnected(), "logged_in": client.IsLoggedIn()})
					}
				case <-c.runCtx.Done():
					return
				case evt, ok := <-qrChan:
					if !ok {
						return
					}
					if evt.Event == "code" {
						qrCount++
						writeWhatsAppQRFile(evt.Code)
						logger.WarnCF("whatsapp", "QR code generated (scan it: WhatsApp > Linked devices)", map[string]any{"n": qrCount})
						qrterminal.GenerateWithConfig(evt.Code, qrterminal.Config{
							Level:      qrterminal.L,
							Writer:     os.Stdout,
							HalfBlocks: true,
						})
					} else {
						clearWhatsAppQRFile()
						logger.WarnCF("whatsapp", "WhatsApp login event", map[string]any{"event": evt.Event})
					}
				}
			}
		}()
	} else {
		clearWhatsAppQRFile() // already linked: no stale QR
		if err := client.Connect(); err != nil {
			return fmt.Errorf("connect: %w", err)
		}
	}

	c.touchActivity()
	c.startHealthCheckLoop()

	startOK = true
	logger.InfoCF("whatsapp", "WhatsApp channel up: media receive/send active", nil)
	c.SetRunning(true)
	logger.InfoC("whatsapp", "WhatsApp native channel connected")
	return nil
}

func (c *WhatsAppNativeChannel) Stop(ctx context.Context) error {
	logger.InfoC("whatsapp", "Stopping WhatsApp native channel")

	// Mark as stopping under reconnectMu so the flag is visible to
	// eventHandler atomically with respect to its wg.Add(1) call.
	// This closes the TOCTOU window where eventHandler could check
	// stopping (false), then Stop sets it true + enters wg.Wait,
	// then eventHandler calls wg.Add(1) — causing a panic.
	c.reconnectMu.Lock()
	c.stopping.Store(true)
	c.reconnectMu.Unlock()

	if c.runCancel != nil {
		c.runCancel()
	}

	// Disconnect the client first so any blocking Connect()/reconnect loops
	// can be interrupted before we wait on the goroutines.
	c.mu.Lock()
	client := c.client
	container := c.container
	c.mu.Unlock()

	if client != nil {
		client.Disconnect()
	}

	// Wait for background goroutines (QR handler, reconnect, health check) to
	// finish in a context-aware way so Stop can be bounded by ctx.
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		// All goroutines have finished.
	case <-ctx.Done():
		// Context canceled or timed out; log and proceed with best-effort cleanup.
		logger.WarnC("whatsapp", fmt.Sprintf("Stop context canceled before all goroutines finished: %v", ctx.Err()))
	}

	// Now it is safe to clear and close resources.
	c.mu.Lock()
	c.client = nil
	c.container = nil
	c.mu.Unlock()

	if container != nil {
		_ = container.Close()
	}
	c.SetRunning(false)
	return nil
}

func (c *WhatsAppNativeChannel) startHealthCheckLoop() {
	c.reconnectMu.Lock()
	if c.stopping.Load() {
		c.reconnectMu.Unlock()
		return
	}
	c.wg.Add(1)
	c.reconnectMu.Unlock()

	go func() {
		defer c.wg.Done()
		c.healthCheckLoop()
	}()
}

func (c *WhatsAppNativeChannel) healthCheckLoop() {
	ticker := time.NewTicker(healthCheckInterval)
	defer ticker.Stop()

	idleLimit := c.healthIdleTimeout
	if idleLimit <= 0 {
		idleLimit = defaultHealthIdleTimeout
	}

	for {
		select {
		case <-c.runCtx.Done():
			return
		case <-ticker.C:
			c.checkConnectionHealth(idleLimit)
		}
	}
}

func (c *WhatsAppNativeChannel) checkConnectionHealth(idleLimit time.Duration) {
	c.reconnectMu.Lock()
	busy := c.reconnecting || c.stopping.Load()
	c.reconnectMu.Unlock()
	if busy {
		return
	}

	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil || client.Store == nil || client.Store.ID == nil {
		return
	}

	if !client.IsConnected() || !client.IsLoggedIn() {
		logger.WarnCF("whatsapp", "WhatsApp health check: connection not active, forcing reconnect", map[string]any{
			"connected": client.IsConnected(),
			"logged_in": client.IsLoggedIn(),
		})
		c.triggerReconnect(true, "health_disconnected")
		return
	}

	lastAct := c.lastActivityTime()
	if lastAct.IsZero() {
		c.touchActivity()
		return
	}

	idle := time.Since(lastAct)
	if idle < idleLimit {
		return
	}

	// No inbound or system events for idleLimit: probe presence with a short
	// timeout, and refresh the connection to clear any half-open zombie socket.
	probeCtx, cancel := context.WithTimeout(c.runCtx, healthProbeTimeout)
	err := client.SendPresence(probeCtx, types.PresenceAvailable)
	cancel()
	if err != nil && !errors.Is(err, whatsmeow.ErrNoPushName) {
		logger.WarnCF("whatsapp", "WhatsApp health probe failed, forcing reconnect", map[string]any{
			"idle":  idle.Round(time.Second).String(),
			"error": err.Error(),
		})
		c.triggerReconnect(true, "health_probe_failed")
		return
	}

	logger.InfoCF("whatsapp", "WhatsApp health check: idle threshold reached with no events, refreshing connection", map[string]any{
		"idle": idle.Round(time.Second).String(),
	})
	c.triggerReconnect(true, "health_idle_refresh")
}

func (c *WhatsAppNativeChannel) eventHandler(evt any) {
	switch v := evt.(type) {
	case *events.Connected:
		c.touchActivity()
		logger.InfoC("whatsapp", "WhatsApp connected")
	case *events.KeepAliveRestored:
		c.touchActivity()
		logger.InfoC("whatsapp", "WhatsApp keepalive restored")
	case *events.KeepAliveTimeout:
		logger.WarnCF("whatsapp", "WhatsApp keepalive timeout", map[string]any{
			"error_count":  v.ErrorCount,
			"last_success": v.LastSuccess.Format(time.RFC3339),
		})
		if v.ErrorCount >= keepAliveTimeoutThreshold {
			c.triggerReconnect(true, "keepalive_timeout")
		}
	case *events.StreamError:
		logger.WarnCF("whatsapp", "WhatsApp stream error, forcing reconnect", map[string]any{
			"code": v.Code,
		})
		c.triggerReconnect(true, "stream_error")
	case *events.StreamReplaced:
		logger.WarnC("whatsapp", "WhatsApp stream replaced by another session")
	case *events.Message:
		c.touchActivity()
		c.handleIncoming(v)
	case *events.UndecryptableMessage:
		c.touchActivity()
		logger.WarnCF("whatsapp", "WhatsApp undecryptable message (retry requested by whatsmeow)", map[string]any{
			"chat":   v.Info.Chat.ToNonAD().String(),
			"sender": v.Info.Sender.ToNonAD().String(),
		})
	case *events.LoggedOut:
		logger.WarnCF("whatsapp", "WhatsApp logged out", map[string]any{"reason": v.Reason.String()})
	case *events.Disconnected:
		logger.InfoCF("whatsapp", "WhatsApp disconnected, will attempt reconnection", nil)
		c.triggerReconnect(false, "disconnected")
	default:
		// Any other server/system event (receipts, presence, history sync, etc.)
		// proves the websocket is still delivering frames from WhatsApp.
		c.touchActivity()
	}
}

func (c *WhatsAppNativeChannel) triggerReconnect(force bool, reason string) {
	c.reconnectMu.Lock()
	if c.reconnecting || c.stopping.Load() {
		c.reconnectMu.Unlock()
		return
	}
	// Check stopping while holding the lock so the check and wg.Add
	// are atomic with respect to Stop() setting the flag + calling
	// wg.Wait(). This prevents the TOCTOU race.
	c.reconnecting = true
	c.wg.Add(1)
	c.reconnectMu.Unlock()

	go func() {
		defer c.wg.Done()
		c.reconnectWithBackoff(force, reason)
	}()
}

func (c *WhatsAppNativeChannel) reconnectWithBackoff(force bool, reason string) {
	defer func() {
		c.reconnectMu.Lock()
		c.reconnecting = false
		c.reconnectMu.Unlock()
	}()

	backoff := reconnectInitial
	forceDisconnect := force

	for {
		select {
		case <-c.runCtx.Done():
			return
		default:
		}

		c.mu.Lock()
		client := c.client
		c.mu.Unlock()
		if client == nil {
			return
		}

		if forceDisconnect || client.IsConnected() {
			if !forceDisconnect && client.IsConnected() && client.IsLoggedIn() {
				c.touchActivity()
				logger.InfoCF("whatsapp", "WhatsApp already connected and logged in, skipping reconnect", map[string]any{"reason": reason})
				return
			}
			logger.InfoCF("whatsapp", "Force-disconnecting stale WhatsApp websocket before reconnect", map[string]any{"reason": reason})
			client.Disconnect()
			select {
			case <-c.runCtx.Done():
				return
			case <-time.After(forceDisconnectPauseDelay):
			}
		}

		logger.InfoCF("whatsapp", "WhatsApp reconnecting", map[string]any{
			"reason":  reason,
			"force":   forceDisconnect,
			"backoff": backoff.String(),
		})
		err := client.Connect()
		if err == nil {
			c.touchActivity()
			logger.InfoCF("whatsapp", "WhatsApp reconnected", map[string]any{"reason": reason})
			return
		}

		if errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			if !forceDisconnect && client.IsConnected() && client.IsLoggedIn() {
				c.touchActivity()
				logger.InfoCF("whatsapp", "WhatsApp already connected during reconnect", map[string]any{"reason": reason})
				return
			}
			// Half-open / zombie socket: tear it down so the next attempt connects cleanly.
			logger.WarnCF("whatsapp", "WhatsApp reconnect hit ErrAlreadyConnected; forcing Disconnect()", map[string]any{"reason": reason})
			client.Disconnect()
			forceDisconnect = true
		} else {
			logger.WarnCF("whatsapp", "WhatsApp reconnect failed", map[string]any{
				"reason": reason,
				"error":  err.Error(),
			})
		}

		select {
		case <-c.runCtx.Done():
			return
		case <-time.After(backoff):
			if backoff < reconnectMax {
				next := time.Duration(float64(backoff) * reconnectMultiplier)
				if next > reconnectMax {
					next = reconnectMax
				}
				backoff = next
			}
		}
	}
}

// unwrapWAMessage peels off WhatsApp container wrappers (DeviceSentMessage,
// EphemeralMessage, ViewOnceMessage/V2, DocumentWithCaptionMessage) so
// self-chat, disappearing-message, and captioned media payloads are not
// silently dropped as empty.
func unwrapWAMessage(m *waE2E.Message) *waE2E.Message {
	for i := 0; i < 6 && m != nil; i++ {
		switch {
		case m.GetDeviceSentMessage().GetMessage() != nil:
			m = m.GetDeviceSentMessage().GetMessage()
		case m.GetEphemeralMessage().GetMessage() != nil:
			m = m.GetEphemeralMessage().GetMessage()
		case m.GetViewOnceMessage().GetMessage() != nil:
			m = m.GetViewOnceMessage().GetMessage()
		case m.GetViewOnceMessageV2().GetMessage() != nil:
			m = m.GetViewOnceMessageV2().GetMessage()
		case m.GetDocumentWithCaptionMessage().GetMessage() != nil:
			m = m.GetDocumentWithCaptionMessage().GetMessage()
		default:
			return m
		}
	}
	return m
}

func (c *WhatsAppNativeChannel) handleIncoming(evt *events.Message) {
	if evt.Message == nil {
		return
	}
	if evt.Info.IsFromMe {
		if c.botSent.has(evt.Info.ID) {
			return // echo of a message this bot sent (text or media): never re-process it
		}
		// Only process IsFromMe messages in the owner's own "Message Yourself" chat;
		// never auto-reply into other people's chats when the owner sends a message from their phone.
		c.mu.Lock()
		cl := c.client
		c.mu.Unlock()
		if cl != nil && cl.Store != nil {
			var selfPN, selfLID types.JID
			if cl.Store.ID != nil {
				selfPN = cl.Store.ID.ToNonAD()
			}
			selfLID = cl.Store.LID.ToNonAD()
			if !isSelfJID(evt.Info.Chat, selfPN, selfLID) {
				return
			}
		}
	}
	// Status updates, broadcast lists, newsletters and bots are never handled.
	if isIgnoredChat(evt.Info.Chat) {
		return
	}
	msg := unwrapWAMessage(evt.Message)
	if msg == nil {
		return
	}
	senderID := evt.Info.Sender.ToNonAD().String()
	chatID := evt.Info.Chat.ToNonAD().String()
	content := msg.GetConversation()
	if content == "" && msg.ExtendedTextMessage != nil {
		content = msg.ExtendedTextMessage.GetText()
	}
	attachment := extractWAMedia(msg)
	if content == "" && attachment != nil {
		content = attachment.caption
	}
	content = utils.SanitizeMessageContent(content)

	if content == "" && attachment == nil {
		return
	}

	metadata := make(map[string]string)
	metadata["message_id"] = evt.Info.ID
	if evt.Info.PushName != "" {
		metadata["user_name"] = evt.Info.PushName
	}
	if evt.Info.Chat.Server == types.GroupServer {
		metadata["peer_kind"] = "group"
		metadata["peer_id"] = chatID
	} else {
		metadata["peer_kind"] = "direct"
		metadata["peer_id"] = senderID
	}

	peerKind := "direct"
	if evt.Info.Chat.Server == types.GroupServer {
		peerKind = "group"
	}
	messageID := evt.Info.ID
	sender := bus.SenderInfo{
		Platform:    "whatsapp",
		PlatformID:  senderID,
		CanonicalID: identity.BuildCanonicalID("whatsapp", senderID),
		DisplayName: evt.Info.PushName,
	}

	allowed, ok := c.allowedSender(sender, evt.Info.Sender, evt.Info.SenderAlt)
	if !ok {
		// Not in allow_from (in any of its phone/LID/non-AD forms): drop message and never download media.
		logger.WarnCF("whatsapp", "WhatsApp message dropped (sender not in allow_from)", map[string]any{
			"sender":     senderID,
			"sender_alt": evt.Info.SenderAlt.ToNonAD().String(),
			"chat":       chatID,
		})
		return
	}

	sender = allowed // the form that matched allow_from (BaseChannel re-checks it)

	// Attachments (images, videos, voice notes, documents) from allowed senders
	// are downloaded and passed to the agent like on Telegram. The download runs
	// OFF whatsmeow's single event loop (a slow download must not stall every
	// other incoming event) while messages of the same chat stay in order.
	body := content
	deliver := func() {
		var mediaPaths []string
		if attachment != nil {
			tag, refs := c.collectInboundMedia(c.runCtx, evt, chatID, attachment)
			mediaPaths = append(mediaPaths, refs...)
			if body != "" {
				body += "\n"
			}
			body += tag
		}

		logger.WarnCF(
			"whatsapp",
			"WhatsApp message received",
			map[string]any{"sender_id": senderID, "chat_id": chatID, "is_from_me": evt.Info.IsFromMe, "has_media": attachment != nil},
		)

		inboundCtx := bus.InboundContext{
			Channel:   "whatsapp",
			ChatID:    chatID,
			SenderID:  senderID,
			MessageID: messageID,
			ChatType:  peerKind,
			Raw:       metadata,
		}

		c.HandleInboundContext(c.runCtx, chatID, body, mediaPaths, inboundCtx, sender)
	}
	c.runOrdered(chatID, attachment != nil, deliver)
}

func (c *WhatsAppNativeChannel) Send(ctx context.Context, msg bus.OutboundMessage) ([]string, error) {
	if !c.IsRunning() {
		return nil, channels.ErrNotRunning
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	c.mu.Lock()
	client := c.client
	c.mu.Unlock()

	if client == nil || !client.IsConnected() {
		return nil, fmt.Errorf("whatsapp connection not established: %w", channels.ErrTemporary)
	}

	// Detect unpaired state: the client is connected (to WhatsApp servers)
	// but has not completed QR-login yet, so sending would fail.
	if client.Store.ID == nil {
		return nil, fmt.Errorf("whatsapp not yet paired (QR login pending): %w", channels.ErrTemporary)
	}

	to, err := parseJID(msg.ChatID)
	if err != nil {
		return nil, fmt.Errorf("invalid chat id %q: %w", msg.ChatID, err)
	}

	waMsg := &waE2E.Message{
		Conversation: proto.String(msg.Content),
	}

	id, err := c.sendWA(ctx, client, to, waMsg)
	if err != nil {
		logger.WarnCF("whatsapp", "WhatsApp send failed", map[string]any{"chat": msg.ChatID, "error": err.Error()})
		if errors.Is(err, whatsmeow.ErrMessageTimedOut) || errors.Is(err, whatsmeow.ErrNotConnected) {
			c.triggerReconnect(true, "send_failed")
		}
		return nil, fmt.Errorf("whatsapp send: %w", channels.ErrTemporary)
	}
	c.touchActivity()
	return []string{id}, nil
}

// parseJID converts a chat ID (phone number or JID string) to types.JID.
func parseJID(s string) (types.JID, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return types.JID{}, fmt.Errorf("empty chat id")
	}
	if strings.Contains(s, "@") {
		return types.ParseJID(s)
	}
	return types.NewJID(s, types.DefaultUserServer), nil
}

// fallbackWAVersion is used when the latest version cannot be fetched and WHATSAPP_CLIENT_VERSION is not set.
var fallbackWAVersion = store.WAVersionContainer{2, 3000, 1057574009}

func setWhatsAppClientVersion(ctx context.Context) {
	if env := strings.TrimSpace(os.Getenv("WHATSAPP_CLIENT_VERSION")); env != "" {
		if v, err := store.ParseVersion(env); err == nil && !v.IsZero() {
			applyWAVersion(v)
			logger.WarnCF("whatsapp", "WhatsApp client version from WHATSAPP_CLIENT_VERSION", map[string]any{"version": v.String()})
			return
		} else if err != nil {
			logger.WarnCF("whatsapp", "invalid WHATSAPP_CLIENT_VERSION, ignoring", map[string]any{"error": err.Error()})
		}
	}
	if v, ok := versionFromFile(); ok {
		applyWAVersion(v)
		logger.WarnCF("whatsapp", "WhatsApp client version from version file", map[string]any{"version": v.String(), "file": waVersionFilePath()})
		return
	}
	vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	latest, err := whatsmeow.GetLatestVersion(vctx, nil)
	if err == nil && latest != nil && !latest.IsZero() {
		applyWAVersion(*latest)
		logger.WarnCF("whatsapp", "WhatsApp client version fetched from web.whatsapp.com", map[string]any{"version": latest.String()})
		return
	}
	applyWAVersion(fallbackWAVersion)
	logger.WarnCF("whatsapp", "could not fetch the latest WhatsApp version, using built-in fallback", map[string]any{"version": fallbackWAVersion.String(), "error": fmt.Sprint(err)})
}

// whatsAppQRFilePath is where the raw QR string of the current login attempt is written, so that another process
// (the hermes /waqr command) can render it as an image. Removed again when the login ends or the device is linked.
func whatsAppQRFilePath() string {
	if p := strings.TrimSpace(os.Getenv("WHATSAPP_QR_FILE")); p != "" {
		return p
	}
	return "/tmp/whatsapp_qr.txt"
}

func writeWhatsAppQRFile(code string) {
	path := whatsAppQRFilePath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(code), 0o600); err != nil {
		logger.WarnCF("whatsapp", "could not write QR file", map[string]any{"error": err.Error()})
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		logger.WarnCF("whatsapp", "could not publish QR file", map[string]any{"error": err.Error()})
	}
}

func clearWhatsAppQRFile() {
	_ = os.Remove(whatsAppQRFilePath())
}

func waVersionFilePath() string {
	if p := strings.TrimSpace(os.Getenv("WHATSAPP_VERSION_FILE")); p != "" {
		return p
	}
	return "/tmp/wa_version.txt"
}

// versionFromFile returns the version written by hermes' wa_version.py, if the file exists, is valid and fresh.
func versionFromFile() (store.WAVersionContainer, bool) {
	path := waVersionFilePath()
	info, err := os.Stat(path)
	if err != nil || time.Since(info.ModTime()) > 24*time.Hour {
		return store.WAVersionContainer{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return store.WAVersionContainer{}, false
	}
	v, err := store.ParseVersion(strings.TrimSpace(string(data)))
	if err != nil || v.IsZero() {
		return store.WAVersionContainer{}, false
	}
	return v, true
}

// applyWAVersion sets the WhatsApp Web version AND the AppVersion that is really sent on the wire.
// whatsmeow (v0.0.0-20260219150138) builds store.BaseClientPayload once at init from its built-in version, and
// store.SetWAVersion does not touch it, so WhatsApp kept receiving the old version ("Client outdated (405)", no QR)
// even when a newer one was configured. Newer whatsmeow versions fixed this upstream.
func applyWAVersion(v store.WAVersionContainer) {
	store.SetWAVersion(v)
	if store.BaseClientPayload != nil && store.BaseClientPayload.UserAgent != nil {
		store.BaseClientPayload.UserAgent.AppVersion = v.ProtoAppVersion()
	}
}
