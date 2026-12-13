package commands

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/sipeed/picoclaw/pkg/persona"
)

const personaUsage = `/persona status | on | off | show | reload | diag
/persona owner me|list|remove <entry>|off   (who may use /persona; empty = every allowed sender)
/persona set <field> <value>   (delay, debounce 6-10, reply_delay 5-15, pause_hours, model, tools, media, ignore_groups on|off, fallback, roman_only, ...)
/persona exclude add|remove|list <numbers>   (many numbers ok; 10 digits get 91 added)
/persona pause <number> <hours>   |   /persona resume <number>
/persona notify on|off   (AI-reply summaries come to this chat)
/persona profile [show | add <text> | set <full prompt text>]   |   /persona schedule [show | set <text>]
/persona live <what I am doing now> [for 2h]  |  /persona live clear   (fills {{LIVE_STATUS}})
/persona mode <number> <respectful|friendly|casual|auto>  |  /persona mode list   (fills {{MODE}})
/persona note <number> [text | clear]   (fills {{CONTACT_SUMMARY}})
/persona learn on|off|status|apply|show|undo|notes   |   /persona learn   (draft PROFILE.md from my messages)
/persona learn daily on|propose|off   (every day: update PROFILE.md from my new messages; "on" applies it, undo any time)
/persona learn hour <0-23>   |   /persona learn sources telegram,discord|none   (channels where my messages to the bot are learned)`

func personaCommand() Definition {
	return Definition{
		Name:        "persona",
		Description: "Manage the WhatsApp auto-reply persona (owner only)",
		Usage:       "/persona status|on|off|show|set|exclude|pause|learn",
		Handler:     handlePersona,
	}
}

func handlePersona(ctx context.Context, req Request, rt *Runtime) error {
	// Strangers never get here: their messages go to the persona pipeline as
	// plain text and are never parsed as commands. Only senders that passed
	// the channel's allow_from check reach the command executor.
	eng := persona.Get()
	if eng == nil {
		return req.Reply("Persona feature is not available in this build/context.")
	}
	if !eng.IsOwner(req.Channel, req.SenderID) {
		return req.Reply("Only the owner can use /persona.")
	}
	rest := strings.TrimSpace(req.Text)
	if i := strings.IndexAny(rest, " \t\n"); i >= 0 {
		rest = strings.TrimSpace(rest[i:])
	} else {
		rest = ""
	}
	sub, args := splitFirst(rest)
	sub = strings.ToLower(sub)

	reload := func() string {
		if rt == nil || rt.ReloadConfig == nil {
			return "\n(Restart or /reload the bot to apply this.)"
		}
		if err := rt.ReloadConfig(); err != nil {
			return "\n(Reload failed: " + err.Error() + " - restart the bot to apply.)"
		}
		out := "\n(Applied.)"
		if st := eng.AgentStatus(); st != "" {
			out += "\nPersona agent: " + st
		}
		return out
	}
	reply := func(s string, err error) error {
		if err != nil {
			return req.Reply("Error: " + err.Error())
		}
		return req.Reply(s)
	}

	switch sub {
	case "", "help":
		return req.Reply(personaUsage)
	case "status":
		return req.Reply(eng.Status())
	case "diag", "selftest", "version":
		return req.Reply(eng.Diag())
	case "show":
		return req.Reply(eng.ShowSettings())
	case "on":
		out, err := eng.AdminAction("on", "", "", 0)
		if err != nil {
			return req.Reply("Error: " + err.Error())
		}
		// Always rebuild: model/tools may have changed while it was off.
		out += reload()
		return req.Reply(out)
	case "reload":
		msg := "Settings and exclude list re-read."
		if probs := eng.ReloadFiles(); len(probs) > 0 {
			msg = "Problem (kept the current values):\n" + strings.Join(probs, "\n")
		}
		if eng.Settings().Get().Enabled {
			msg += reload()
		}
		return req.Reply(msg)
	case "owner":
		act, arg := splitFirst(args)
		switch strings.ToLower(act) {
		case "me", "add":
			if err := eng.AddOwner(req.Channel, req.SenderID); err != nil {
				return req.Reply("Error: " + err.Error())
			}
			return req.Reply("You are now an owner. Only owners can use /persona from now on.\nOwners: " +
				strings.Join(eng.Settings().Get().Owners, ", "))
		case "list", "":
			o := eng.Settings().Get().Owners
			if len(o) == 0 {
				return req.Reply("No owners set: every allowed sender can use /persona. Lock it with /persona owner me")
			}
			return req.Reply("Owners: " + strings.Join(o, ", "))
		case "remove", "rm":
			return reply("Removed.", eng.RemoveOwner(arg))
		case "off":
			_, _, err := eng.Settings().SetField("owners", "none")
			return reply("Owner lock removed: every allowed sender can use /persona.", err)
		}
		return req.Reply("Usage: /persona owner me|list|remove <entry>|off")
	case "off":
		return reply(eng.AdminAction("off", "", "", 0))
	case "set":
		field, value := splitFirst(args)
		if field == "" {
			return req.Reply("Usage: /persona set <field> <value>")
		}
		msg, needReload, err := eng.Settings().SetField(field, value)
		if err != nil {
			return req.Reply("Error: " + err.Error())
		}
		out := "Saved: " + msg
		if needReload && eng.Settings().Get().Enabled {
			out += reload()
		}
		return req.Reply(out)
	case "exclude":
		act, nums := splitFirst(args)
		switch strings.ToLower(act) {
		case "add":
			return reply(eng.AdminAction("exclude_add", nums, "", 0))
		case "remove", "rm", "del":
			return reply(eng.AdminAction("exclude_remove", nums, "", 0))
		case "list", "":
			return reply(eng.AdminAction("exclude_list", "", "", 0))
		}
		return req.Reply("Usage: /persona exclude add|remove|list <numbers>")
	case "pause":
		num, hrs, okNum := persona.SplitLeadingNumber(args)
		h, err := strconv.ParseFloat(strings.TrimSpace(hrs), 64)
		if !okNum || err != nil {
			return req.Reply("Usage: /persona pause <number> <hours>")
		}
		return reply(eng.AdminAction("pause", num, "", h))
	case "resume":
		if strings.TrimSpace(args) == "" {
			return req.Reply("Usage: /persona resume <number>")
		}
		return reply(eng.AdminAction("pause", args, "", 0))
	case "notify":
		switch strings.ToLower(strings.TrimSpace(args)) {
		case "on":
			err := eng.Settings().Update(func(s *persona.Settings) {
				s.NotifyOwner, s.NotifyChannel, s.NotifyChatID = true, req.Channel, req.ChatID
			})
			return reply("Okay, AI-reply summaries will be sent to this chat.", err)
		case "off":
			err := eng.Settings().Update(func(s *persona.Settings) { s.NotifyOwner = false })
			return reply("Okay, no more summaries.", err)
		}
		return req.Reply("Usage: /persona notify on|off")
	case "profile":
		act, text := splitFirst(args)
		switch strings.ToLower(act) {
		case "", "show":
			return reply(eng.AdminAction("profile_show", "", "", 0))
		case "add":
			return reply(eng.AdminAction("profile_append", "", text, 0))
		case "set":
			return reply(eng.AdminAction("profile_set", "", text, 0))
		}
		return req.Reply("Usage: /persona profile [show | add <text> | set <full prompt text>]")
	case "live":
		if strings.EqualFold(strings.TrimSpace(args), "clear") {
			return reply(eng.AdminAction("live_clear", "", "", 0))
		}
		if strings.TrimSpace(args) == "" {
			if t := eng.LiveText(); t != "" {
				return req.Reply("Live status: " + t)
			}
			return req.Reply("No live status set. Usage: /persona live Library madhe aahe, 6 nantar free for 3h")
		}
		return reply(eng.AdminAction("live_set", "", args, 0))
	case "mode":
		if strings.EqualFold(strings.TrimSpace(args), "list") || strings.TrimSpace(args) == "" {
			return reply(eng.AdminAction("mode_list", "", "", 0))
		}
		num, mode, okNum := persona.SplitLeadingNumber(args)
		if !okNum {
			return req.Reply("Usage: /persona mode <number> <respectful|friendly|casual|auto>")
		}
		return reply(eng.AdminAction("mode_set", num, mode, 0))
	case "note":
		num, text, okNum := persona.SplitLeadingNumber(args)
		if !okNum {
			return req.Reply("Usage: /persona note <number> [text | clear]")
		}
		if text == "" {
			return reply(eng.AdminAction("note_show", num, "", 0))
		}
		return reply(eng.AdminAction("note_add", num, text, 0))
	case "schedule":
		act, text := splitFirst(args)
		switch strings.ToLower(act) {
		case "", "show":
			return reply(eng.AdminAction("schedule_show", "", "", 0))
		case "set":
			return reply(eng.AdminAction("schedule_set", "", text, 0))
		}
		return req.Reply("Usage: /persona schedule [show | set <text>]")
	case "learn":
		act, larg := splitFirst(args)
		act = strings.ToLower(act)
		switch act {
		case "on", "off":
			_, _, err := eng.Settings().SetField("learn", act)
			if err != nil {
				return req.Reply("Error: " + err.Error())
			}
			if act == "on" {
				return req.Reply("Learning is ON. I keep short copies of messages YOU write (your WhatsApp chats, and your " +
					"messages to me on: " + strings.Join(eng.Settings().Get().LearnChannels, ", ") + ") in persona/samples.jsonl " +
					"(max 500, secret-like text skipped). PROFILE.md changes only when you approve, or daily if you turn on " +
					"/persona learn daily on.\nYou can also drop a WhatsApp chat export into persona/samples_import.txt.\n" +
					"Turn off anytime: /persona learn off")
			}
			return req.Reply("Learning is OFF (daily update stops too). Collected samples stay in persona/samples.jsonl - delete the file to remove them.")
		case "status":
			return req.Reply(eng.LearnStatus())
		case "notes":
			return reply(eng.AdminAction("learned_show", "", "", 0))
		case "daily":
			mode := strings.ToLower(strings.TrimSpace(larg))
			switch mode {
			case "on", "apply":
				mode = "apply"
			case "propose", "off":
			default:
				return req.Reply("Usage: /persona learn daily on|propose|off")
			}
			err := eng.Settings().Update(func(s *persona.Settings) {
				s.LearnDaily = mode
				if mode != "off" {
					s.LearnConsent = true
					s.LearnNotifyChannel, s.LearnNotifyChatID = req.Channel, req.ChatID
				}
			})
			if err != nil {
				return req.Reply("Error: " + err.Error())
			}
			eng.StartDaily()
			s := eng.Settings().Get()
			switch mode {
			case "apply":
				return req.Reply(fmt.Sprintf("Daily update ON: every day at %02d:00 (UTC%+d:%02d) I update PROFILE.md from my new messages "+
					"and tell you here. Old versions are kept; undo with /persona learn undo. Change the time: /persona learn hour <0-23>",
					s.LearnHour, s.LearnUTCOffsetMin/60, absInt(s.LearnUTCOffsetMin%60)))
			case "propose":
				return req.Reply("Daily draft ON: every day I send a PROFILE.md draft here; nothing changes until /persona learn apply.")
			}
			return req.Reply("Daily update OFF.")
		case "hour":
			if _, _, err := eng.Settings().SetField("learn_hour", larg); err != nil {
				return req.Reply("Error: " + err.Error())
			}
			eng.StartDaily()
			return req.Reply("Daily update time set to " + strings.TrimSpace(larg) + ":00.")
		case "sources":
			if strings.TrimSpace(larg) == "" {
				return req.Reply("Learning from: " + strings.Join(eng.Settings().Get().LearnChannels, ", ") +
					"\nChange: /persona learn sources telegram,discord  (only channels where allow_from is just you!)  or none")
			}
			if _, _, err := eng.Settings().SetField("learn_channels", larg); err != nil {
				return req.Reply("Error: " + err.Error())
			}
			return req.Reply("Saved. Learning from my messages to the bot on: " + strings.Join(eng.Settings().Get().LearnChannels, ", "))
		case "undo":
			if err := eng.UndoProfile(); err != nil {
				return req.Reply("Error: " + err.Error())
			}
			return req.Reply("Previous version restored.")
		case "apply":
			if err := eng.ApplyProposal(); err != nil {
				return req.Reply("Error: " + err.Error())
			}
			return req.Reply("Learning target updated (old version kept; undo: /persona learn undo).")
		case "show":
			data, err := os.ReadFile(eng.ProposalPath())
			if err != nil {
				return req.Reply("No proposal yet. Run /persona learn")
			}
			return req.Reply(string(data))
		case "":
			_ = req.Reply("Working on a PROFILE.md draft from your messages...")
			out, err := eng.LearnNow(ctx)
			if err != nil {
				return req.Reply("Error: " + err.Error())
			}
			return req.Reply("Proposed PROFILE.md (NOT active yet):\n\n" + out +
				"\n\nApprove: /persona learn apply\nOr edit persona/PROFILE.proposed.md first, then apply.\n" +
				"Add a fix: /persona profile add <text>")
		}
		return req.Reply("Usage: /persona learn on|off|status|daily|hour|sources|apply|show|undo")
	}
	return req.Reply("Unknown subcommand.\n" + personaUsage)
}

func splitFirst(s string) (first, rest string) {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, " \t\n"); i >= 0 {
		return s[:i], strings.TrimSpace(s[i:])
	}
	return s, ""
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
