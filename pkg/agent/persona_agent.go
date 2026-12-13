package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/persona"
	"github.com/sipeed/picoclaw/pkg/providers"
)

// personaAgentID is the dedicated, restricted agent that answers strangers.
const personaAgentID = "persona"

// personaEmptySentinel marks "the model returned nothing" so it is never sent.
const personaEmptySentinel = "\x00persona-empty\x00"

// addPersonaAgent initialises the persona feature for this registry and, when
// the feature is enabled, creates the restricted "persona" agent: its own
// workspace (<workspace>/persona), its own (lite) model, a tool allowlist that
// is enforced in code (not read from AGENT.md), no MCP, a fixed system prompt
// built from PROFILE.md, and no shared MEMORY.md.
func (r *AgentRegistry) addPersonaAgent(cfg *config.Config, provider providers.LLMProvider) {
	if strings.TrimSpace(cfg.Agents.Defaults.Workspace) == "" {
		return
	}
	ws := resolveAgentWorkspace(&config.AgentConfig{Default: true}, &cfg.Agents.Defaults)

	opts := persona.InitOptions{Workspace: ws}
	if b, err := json.Marshal(cfg); err == nil {
		opts.SecretJSON = append(opts.SecretJSON, b)
	}
	if p := strings.TrimSpace(os.Getenv("PICOCLAW_CONFIG")); p != "" {
		opts.SecretFile = append(opts.SecretFile, p)
	}
	if h := strings.TrimSpace(os.Getenv("PICOCLAW_HOME")); h != "" {
		opts.SecretFile = append(opts.SecretFile, filepath.Join(h, "config.json"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		opts.SecretFile = append(opts.SecretFile, filepath.Join(home, ".picoclaw", "config.json"))
	}
	eng, err := persona.Init(opts)
	if err != nil || eng == nil {
		logger.WarnCF("persona", "persona feature unavailable", map[string]any{"error": fmt.Sprint(err)})
		return
	}
	for _, f := range opts.SecretFile {
		eng.AddSecretFile(f)
	}
	eng.SetBuild(config.FormatVersion())
	s := eng.Settings().Get()
	if !s.Enabled && !s.LearnConsent {
		// Learning (daily PROFILE update) needs the model even when replies are off.
		eng.SetAgentStatus("not running (feature is off)")
		return
	}
	if s.Model != "" {
		if _, err := cfg.GetModelConfig(s.Model); err != nil {
			msg := fmt.Sprintf("model %q is not in model_list; persona will NOT reply until fixed", s.Model)
			logger.ErrorCF("persona", msg, nil)
			eng.SetAgentStatus("not running: " + msg)
			return
		}
	}

	dir := persona.Dir(ws)
	d := cfg.Agents.Defaults
	d.Workspace = dir
	d.MaxTokens = s.MaxOutputTokens
	d.MaxToolIterations = 4
	d.SummarizeMessageThreshold = s.HistoryWindow
	d.ModelFallbacks = nil // never silently fall back to an expensive model
	d.Routing = nil
	d.RestrictToWorkspace = true
	temp := s.Temperature // low: a small model invents less
	d.Temperature = &temp

	ac := &config.AgentConfig{
		ID:                  personaAgentID,
		Name:                "persona",
		Workspace:           dir,
		ForcedToolAllowlist: persona.EffectiveTools(s.Tools),
		ForceNoMCP:          true,
	}
	if s.Model != "" {
		ac.Model = &config.AgentModelConfig{Primary: s.Model, Fallbacks: []string{}}
	}
	inst := NewAgentInstance(ac, &d, cfg, provider)
	if inst == nil {
		eng.SetAgentStatus("not running: could not create agent")
		return
	}
	tools := persona.EffectiveTools(s.Tools)
	if inst.ContextBuilder != nil {
		inst.ContextBuilder.SetFixedSystemPrompt(func() string { return eng.SystemPrompt(tools) })
	}
	// Persona-only tools. They pass through the same enforced allowlist.
	inst.Tools.Register(persona.NewContactMemoryTool(eng.Memory(), func(channel, chatID string) string {
		key, _ := persona.Canon(chatID, eng.Resolve(channel))
		return key
	}))
	inst.Tools.Register(persona.NewOwnerScheduleTool(dir))

	r.mu.Lock()
	r.agents[personaAgentID] = inst
	r.mu.Unlock()
	eng.SetAgentStatus(fmt.Sprintf("running (model %s)", inst.Model))
	logger.InfoCF("persona", "persona agent ready", map[string]any{
		"model": inst.Model, "tools": strings.Join(tools, ","), "workspace": dir})
}

// addPersonaAdminTool gives the owner-facing agents the persona_admin tool.
// The persona agent itself never gets it (it is on the hard denylist).
func (r *AgentRegistry) addPersonaAdminTool() {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for id, inst := range r.agents {
		if id == personaAgentID || inst == nil || inst.Tools == nil {
			continue
		}
		inst.Tools.Register(persona.AdminTool{})
	}
}

// installPersona wires the engine to this loop: responder (restricted agent),
// drafter (tone study) and owner notifications over the message bus.
func (al *AgentLoop) installPersona() {
	eng := persona.Get()
	if eng == nil {
		return
	}
	b := &personaBridge{al: al}
	eng.SetResponder(b)
	eng.SetDrafter(b)
	eng.SetNotifier(func(ctx context.Context, channel, chatID, text string) error {
		if al.bus == nil {
			return fmt.Errorf("no bus")
		}
		return al.bus.PublishOutbound(ctx, bus.OutboundMessage{Channel: channel, ChatID: chatID, Content: text})
	})
	if cur := al.GetRegistry(); cur != nil {
		eng.SetNeedsAgent(func() bool {
			_, ok := al.GetRegistry().GetAgent(personaAgentID)
			return ok
		})
	}
}

type personaBridge struct {
	al *AgentLoop
	// mu serialises persona turns: one chat's prompt values are active at a
	// time, and the model (often a small, rate-limited one) is never hit in parallel.
	mu sync.Mutex
}

func (b *personaBridge) agent() (*AgentInstance, error) {
	reg := b.al.GetRegistry()
	if reg == nil {
		return nil, fmt.Errorf("no registry")
	}
	inst, ok := reg.GetAgent(personaAgentID)
	if !ok || inst == nil {
		return nil, fmt.Errorf("persona agent is not running")
	}
	return inst, nil
}

// Reply runs one persona turn. The sender key and the session are chosen here,
// in code: the session is isolated per sender and slash-commands are never
// interpreted (this path bypasses the command executor entirely).
func (b *personaBridge) Reply(ctx context.Context, req persona.ReplyRequest) (string, error) {
	inst, err := b.agent()
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if eng := persona.Get(); eng != nil {
		eng.SetCurrentVars(req.Vars)
	}
	ctx = persona.WithSender(ctx, req.SenderKey)
	sessionKey := "agent:" + personaAgentID + ":" + req.Channel + ":direct:" + persona.FileID(req.SenderKey)
	inbound := &bus.InboundContext{
		Channel:  req.Channel,
		ChatID:   req.ChatID,
		ChatType: "direct",
		SenderID: req.SenderID,
	}
	// The stranger's text is framed so it can never look like a "/command" to
	// anything between here and the model (see persona.IncomingFrame).
	framed := persona.FrameIncoming(req.Text)
	dispatch := DispatchRequest{
		SessionKey:     sessionKey,
		InboundContext: inbound,
		UserMessage:    framed,
	}
	out, err := b.al.runAgentLoop(ctx, inst, processOptions{
		Dispatch:             dispatch,
		SessionKey:           sessionKey,
		Channel:              req.Channel,
		ChatID:               req.ChatID,
		SenderID:             req.SenderID,
		SenderDisplayName:    req.DisplayName,
		UserMessage:          framed,
		DefaultResponse:      personaEmptySentinel,
		EnableSummary:        true,
		SendResponse:         false, // the engine sends (pacing, echo tracking, owner re-check)
		SuppressToolFeedback: true,
	})
	if err != nil {
		return "", err
	}
	// Never let internal fallback texts (empty response, tool-iteration limit,
	// attachment summary) reach a stranger.
	return sanitizePersonaOutput(out)
}

// sanitizePersonaOutput rejects internal fallback texts.
func sanitizePersonaOutput(out string) (string, error) {
	switch strings.TrimSpace(out) {
	case "", personaEmptySentinel, defaultResponse, toolLimitResponse, handledToolResponseSummary:
		return "", fmt.Errorf("persona agent produced no usable reply")
	}
	return out, nil
}

// Complete is one direct, tool-less completion with the persona model.
func (b *personaBridge) Complete(ctx context.Context, system, user string) (string, error) {
	inst, err := b.agent()
	if err != nil {
		return "", err
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	resp, err := inst.Provider.Chat(cctx, []providers.Message{
		{Role: "system", Content: system},
		{Role: "user", Content: user},
	}, nil, inst.Model, map[string]any{"max_tokens": 1500, "temperature": 0.3})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Content), nil
}
