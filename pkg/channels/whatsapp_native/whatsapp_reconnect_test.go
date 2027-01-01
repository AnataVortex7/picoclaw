//go:build whatsapp_native

package whatsapp

import (
	"context"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
)

func TestConfigureWhatsMeowKeepAlive(t *testing.T) {
	configureWhatsMeowKeepAlive()

	if whatsmeow.KeepAliveIntervalMin != waKeepAliveIntervalMin {
		t.Fatalf("KeepAliveIntervalMin = %v, want %v", whatsmeow.KeepAliveIntervalMin, waKeepAliveIntervalMin)
	}
	if whatsmeow.KeepAliveIntervalMax != waKeepAliveIntervalMax {
		t.Fatalf("KeepAliveIntervalMax = %v, want %v", whatsmeow.KeepAliveIntervalMax, waKeepAliveIntervalMax)
	}
	if whatsmeow.KeepAliveResponseDeadline != waKeepAliveResponseDeadline {
		t.Fatalf("KeepAliveResponseDeadline = %v, want %v", whatsmeow.KeepAliveResponseDeadline, waKeepAliveResponseDeadline)
	}
	if whatsmeow.KeepAliveMaxFailTime != waKeepAliveMaxFailTime {
		t.Fatalf("KeepAliveMaxFailTime = %v, want %v", whatsmeow.KeepAliveMaxFailTime, waKeepAliveMaxFailTime)
	}
}

func TestParseHealthIdleTimeout(t *testing.T) {
	t.Setenv("WHATSAPP_HEALTH_IDLE_TIMEOUT", "")
	if got := parseHealthIdleTimeout(); got != defaultHealthIdleTimeout {
		t.Fatalf("empty env = %v, want %v", got, defaultHealthIdleTimeout)
	}

	t.Setenv("WHATSAPP_HEALTH_IDLE_TIMEOUT", "6m")
	if got := parseHealthIdleTimeout(); got != 6*time.Minute {
		t.Fatalf("6m env = %v, want 6m", got)
	}

	t.Setenv("WHATSAPP_HEALTH_IDLE_TIMEOUT", "10s")
	if got := parseHealthIdleTimeout(); got != defaultHealthIdleTimeout {
		t.Fatalf("too-short env = %v, want %v", got, defaultHealthIdleTimeout)
	}

	t.Setenv("WHATSAPP_HEALTH_IDLE_TIMEOUT", "invalid")
	if got := parseHealthIdleTimeout(); got != defaultHealthIdleTimeout {
		t.Fatalf("invalid env = %v, want %v", got, defaultHealthIdleTimeout)
	}
}

func TestEventHandler_ActivityAndReconnectTriggers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch := &WhatsAppNativeChannel{
		runCtx:    ctx,
		runCancel: cancel,
	}

	// Connected and KeepAliveRestored should update lastActivity.
	ch.eventHandler(&events.Connected{})
	t1 := ch.lastActivityTime()
	if t1.IsZero() {
		t.Fatal("expected lastActivity to be set on Connected")
	}

	time.Sleep(5 * time.Millisecond)
	ch.eventHandler(&events.KeepAliveRestored{})
	t2 := ch.lastActivityTime()
	if !t2.After(t1) {
		t.Fatalf("expected lastActivity to advance on KeepAliveRestored: t1=%v t2=%v", t1, t2)
	}

	// Error/disconnect events must NOT advance lastActivity.
	ch.eventHandler(&events.KeepAliveTimeout{ErrorCount: 1, LastSuccess: t2})
	if got := ch.lastActivityTime(); !got.Equal(t2) {
		t.Fatalf("KeepAliveTimeout should not advance lastActivity: got %v, want %v", got, t2)
	}

	// ErrorCount == 1 should not trigger reconnect yet.
	ch.reconnectMu.Lock()
	reconnecting := ch.reconnecting
	ch.reconnectMu.Unlock()
	if reconnecting {
		t.Fatal("did not expect reconnect on single KeepAliveTimeout (ErrorCount=1)")
	}

	// StreamError and KeepAliveTimeout(ErrorCount>=2) should safely invoke triggerReconnect
	// and exit cleanly when client is nil without panicking or leaking goroutines.
	ch.eventHandler(&events.StreamError{Code: "515"})
	ch.wg.Wait()

	ch.eventHandler(&events.KeepAliveTimeout{ErrorCount: keepAliveTimeoutThreshold, LastSuccess: t2})
	ch.wg.Wait()

	// Once stopping is set, triggerReconnect must be a no-op (no wg.Add panic).
	ch.stopping.Store(true)
	ch.eventHandler(&events.StreamError{Code: "515"})
	ch.eventHandler(&events.Disconnected{})
	ch.wg.Wait()
}
