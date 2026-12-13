# Persona: auto-reply as the owner (WhatsApp)

> Deploying? Read [persona-deploy.md](persona-deploy.md) first: it shows how to check that the new build is really running (`/persona diag`).

Strangers who message the owner's linked WhatsApp account get a short reply
**written as the owner** from a separate, restricted, cheap agent - but only if
the owner has not answered that chat within a delay (default 4 minutes).

Everything for allowed senders (`allow_from`) is unchanged: they still talk to
the full agent. `IsAllowed` semantics (empty list = everyone) are unchanged; with
an empty `allow_from` nobody is a stranger, so the persona never triggers.

## Self-chat vs. others

* **Self-chat** (your own "message yourself" chat) and chats with people in
  `allow_from` talk to the full agent exactly as before. The persona never
  touches them: a message there is never treated as a stranger, never starts a
  timer and never pauses anything (your words there still teach your tone when
  learning is on).
* **Others** (not in `allow_from`) get the persona, with the timing below.
* **Groups, status updates, broadcast lists, newsletters and bots: strictly off.**
  The persona never handles them. In the WhatsApp channel itself status updates,
  broadcast lists, newsletters and bots are now always ignored (before this, a
  status post from an allowed contact could reach the agent). Optionally
  `/persona set ignore_groups on` drops group chats completely for the whole
  WhatsApp channel (default off, so existing group setups keep working).

## Human-like timing

1. The first message starts the wait (`delay_seconds`, default 240 s, only so
   you can answer first).
2. **Debounce (6-10 s, `/persona set debounce 6-10`):** when the wait is over and
   the sender wrote a moment ago (3-4 short messages in a row), the persona waits
   until they have been quiet for a random 6-10 s and then answers **once** for all
   of them. The total wait is still capped at `delay_seconds x max_wait_multiplier`.
3. **Random delay (5-15 s, `/persona set reply_delay 5-15`):** the reply is never
   instant. "typing..." appears as soon as the answer is being prepared and stays
   (refreshed every 8 s) until a random 5-15 s have passed since then (the model's
   own thinking time counts), then the message is sent. With `||` the next message
   gets its own short typing pause (1.5-4 s).

## How it works

1. A direct text message arrives from a sender who is **not** in `allow_from`.
   Groups, broadcasts, status, newsletters and bots are never handled.
2. Excluded numbers and chats the owner is already talking in (paused) are dropped.
3. The first pending message starts a timer (`delay_seconds`, with +/- jitter).
   More messages are batched; when the timer fires the debounce (below) waits for
   the sender to go quiet (capped at `delay_seconds x max_wait_multiplier`).
4. When the timer fires:
   * if the owner sent anything in that chat after the first pending message
     (from the phone, WhatsApp Web, any device) -> nothing is sent and the chat
     is paused for `pause_after_owner_hours` (default 6);
   * otherwise the persona agent answers once for the whole batch.
5. Replies go out through a single paced queue (gap between any two sends, random
   5-15 s "typing...") and the owner check is repeated right before sending.

The bot's own messages come back from WhatsApp as "sent by me" events. They are
recognised by message id (the id is registered *before* sending) and never count
as an owner reply.

## Setup

1. Make sure the linked WhatsApp account is **your own number** (otherwise
   "owner replied" cannot be detected) and that `allow_from` lists the people
   who may use the full agent (you, family...).
2. Create `<workspace>/persona/PROFILE.md` (see template below). Optional:
   `<workspace>/persona/schedule.md`.
3. Pick a cheap model that exists in `model_list`: `/persona set model <name>`.
4. Add contacts that must never get an AI reply:
   `/persona exclude add 9876543210, 9811122233, 919000000001`
   (10-digit numbers get `91` added; 12-digit numbers starting `91` are kept.)
5. Optional: `/persona notify on` (one-line summaries come to the chat you run it in).
6. `/persona on`. For a first test use a short delay: `/persona set delay 30`.

## Commands (owner only: Telegram and WhatsApp, from allowed chats)

| Command | What it does |
|---|---|
| `/persona status` | state, delay, model, tools, pending/paused chats, counters |
| `/persona on` / `off` | enable / disable (off cancels pending replies) |
| `/persona show` | current settings |
| `/persona set <field> <value>` | `delay`, `pause_hours`, `model`, `tools`, `media`, `disclosure`, `per_sender_hour`, `per_sender_day`, `global_hour`, `global_day`, `cooldown`, `max_input`, `max_output`, `max_reply`, `history`, `notify`, `learn` |
| `/persona exclude add <numbers>` | add many numbers (comma/newline/space separated) |
| `/persona exclude remove <numbers>` | remove numbers |
| `/persona exclude list` | show the list |
| `/persona pause <number> <hours>` / `resume <number>` | silence the AI for one contact |
| `/persona notify on|off` | AI-reply summaries to this chat |
| `/persona profile [show \| add <text> \| set <text>]` | view / append to / replace PROFILE.md (old one kept as .bak) |
| `/persona live <text> [for 2h]` / `live clear` | what you are doing now (`{{LIVE_STATUS}}`) |
| `/persona mode <number> <mode>` / `mode list` | per-contact mode (`{{MODE}}`) |
| `/persona note <number> [text \| clear]` | your notes about a contact (`{{CONTACT_SUMMARY}}`) |
| `/persona schedule [show \| set <text>]` | view / replace schedule.md |
| `/persona learn on\|off\|status` | consent to keep copies of **your own** messages (status shows counters) |
| `/persona learn` | draft a PROFILE.md proposal from them and send it to you |
| `/persona learn show` / `apply` / `undo` | read the proposal / activate it / restore the previous PROFILE.md |
| `/persona learn daily on\|propose\|off` | every day update PROFILE.md automatically (`on`), or only send a draft (`propose`) |
| `/persona learn hour <0-23>` | time of the daily run (default 04:00, India time) |
| `/persona learn sources telegram,discord\|none` | channels where your messages TO THE BOT are learned (default `telegram`) |

You can also tell the normal agent in plain words ("don't auto-reply to
9876543210 and 9811122233", "show the exclude list", "add to my profile: I
prefer short replies"). It uses the `persona_admin` tool, which only owner-facing
agents have (the persona agent cannot call it).

## Small / lite models: low load, fewer inventions

* **One cheap call per reply.** `tools` defaults to `[]`: the live status,
  schedule and contact notes are put into the prompt, so there are no tool
  round-trips and no tool schemas to pay for. Persona turns run one at a time.
* **Short prompt.** The built-in wrapper is ~200 words; keep PROFILE.md short too.
* **Code-level guards (not just the prompt).** A reply is NOT sent when it
  mentions AI/bot/auto-reply, OTP/password/PIN, contains a number of 3+ digits that
  is not in the known facts (invented amounts, phone numbers), contains a word from
  `blocked_words` (whole-word match), or Devanagari script when `roman_only` is on.
  Then `fallback_reply` is sent instead (empty = send nothing).
* **Low temperature** (default 0.3, recommended 0.2), `max_output_tokens` ~120,
  `history_window` ~6, input capped to `max_input_chars`.
* **Several messages:** a reply containing `||` is sent as separate messages
  (`max_parts`, default 2) with a short human pause between them.

Placeholders in PROFILE.md, filled for every chat:

| Placeholder | Source |
|---|---|
| `{{LIVE_STATUS}}` | `/persona live <text> [for 2h]` (expires), else the start of `schedule.md` |
| `{{CONTACT_NAME}}` | the sender's WhatsApp name |
| `{{MODE}}` | `/persona mode <number> respectful\|friendly\|casual\|auto` |
| `{{CONTACT_SUMMARY}}` | `/persona note <number> <text>` (you write it, the model cannot) |

Ready-made example: `docs/guides/persona-examples/akshay/` (PROFILE.md in
Marathish with the placeholders, and a lite-model `settings.json`). Install it by
pasting the text into Telegram: `/persona profile set <paste the whole PROFILE.md>`.

## Learning your tone (optional, needs your consent)

`/persona learn on` stores short copies of messages **you** send to people
(max 500, direct chats only, secret-like text skipped) in
`persona/samples.jsonl`. WhatsApp does not give old history to linked devices,
so collection starts from the moment you turn it on. You can also export a chat
from the phone and save it as `persona/samples_import.txt` (the last 24 KB are used).
`/persona learn` asks the persona model to draft a PROFILE.md from your messages
(and merge with the current profile), saves it as `PROFILE.proposed.md` and sends
it to you. Nothing changes until you run `/persona learn apply` (the old file is
kept as `PROFILE.md.bak`). Run it again later to update the profile.
`/persona learn off` stops collecting; delete `samples.jsonl` to erase it.

### What the learning updates (`learn_target`)

* `learned` (default): `PROFILE.learned.md`, at most 12 lines of **style only**
  (your repeated words/phrases, greetings, message length, language mix). It is
  added to the prompt below your PROFILE.md with lower priority. Facts are never
  learned automatically, so a small model cannot be fed wrong "facts". Your
  hand-written PROFILE.md is never rewritten. See it: `/persona learn notes`.
* `profile`: the model rewrites PROFILE.md itself (`/persona set learn_target profile`).

### Daily automatic update

`/persona learn daily on` turns on consent and a daily job (default 04:00 India
time, `learn_hour` / `learn_utc_offset_min` in settings). Each day, if at least
`learn_min_new` (5) new messages were collected, the persona model refreshes the
learning target (see above) from the old notes + the new messages, applies it, and
tells you in the chat where you ran the command. If the server was asleep at 04:00
(free hosts), the job catches up about 3 minutes after the next start.
Safety: the old profile is kept (`PROFILE.md.bak` and `PROFILE.history/`, last 14),
`/persona learn undo` restores it, drafts that look like secrets, are incomplete
or are far shorter than the current profile are NOT applied (they are sent to
you as a proposal instead). Use `propose` instead of `on` if you want to approve
every change.

What is learned from: your own messages in WhatsApp chats (sent from any device,
never the bot's own replies) and what you type to the bot on the channels in
`learn_channels` (default: telegram). Only list channels whose `allow_from` is
just you, otherwise other people's writing would shape your profile.

## Files (all under `<workspace>/persona/`, backed up with the workspace)

| File | Owner | Purpose |
|---|---|---|
| `settings.json` | feature / commands | settings (survive restarts; `config.json` can be regenerated) |
| `PROFILE.md` | you | tone, language, style, shareable facts, FAQ, what is allowed |
| `schedule.md` | you | availability, readable by the persona via `owner_schedule` |
| `exclude.json` | commands | numbers + LIDs that never get replies |
| `contacts/<hash>.md` | persona | notes about one contact each (8 KB cap) |
| `pending.json`, `state.json` | engine | queued replies, pauses, counters (restart-safe) |
| `samples.jsonl`, `PROFILE.proposed.md`, `PROFILE.history/` | learn | tone-study data, draft, old profiles |

Environment defaults (used only when `settings.json` does not set the value):
`PICOCLAW_PERSONA_ENABLED`, `_DELAY_SECONDS`, `_MODEL`, `_PAUSE_AFTER_OWNER_HOURS`,
`_MAX_AGE_MINUTES`, `_TOOLS`, `_DISCLOSURE_TEXT`, `_NOTIFY_OWNER`, `_MEDIA_REPLY`.

### Example `settings.json`

```json
{
  "enabled": true,
  "delay_seconds": 240,
  "jitter_percent": 20,
  "pause_after_owner_hours": 6,
  "max_age_minutes": 30,
  "model": "gemini-flash-lite",
  "tools": [],
  "media_reply": "ignore",
  "disclosure_text": "",
  "max_input_chars": 1500,
  "max_output_tokens": 400,
  "max_reply_chars": 600,
  "cooldown_seconds": 60,
  "per_sender_per_hour": 3,
  "per_sender_per_day": 6,
  "global_per_hour": 10,
  "global_per_day": 60,
  "send_gap_min_sec": 3,
  "send_gap_max_sec": 8,
  "debounce_min_sec": 6,
  "debounce_max_sec": 10,
  "reply_delay_min_sec": 5,
  "reply_delay_max_sec": 15,
  "ignore_groups": false,
  "notify_owner": true,
  "notify_channel": "telegram",
  "notify_chat_id": "123456789"
}
```

### `PROFILE.md` template

```markdown
## Tone
Friendly, relaxed, short messages. No formal greetings.

## Language
Reply in the language the person used. I mix Marathi and English when chatting
in Roman letters.

## Style
1-2 short lines. Occasionally "bhava", "ok done". No emojis except a thumbs up.

## Shareable facts
- I am a student and a developer.
- I usually reply in the evening.

## Allowed
- I can confirm that I got the message and will reply personally.

## Never do
- Never agree to meetings, payments, loans or favours; say I will confirm.
- Never share my address, other people's numbers or anything private.
```

`schedule.md` can be plain text, e.g. `Mon-Fri 10:00-17:00 in college (slow replies). Free after 19:00.`

## Who may use `/persona` (owner lock)

By default every sender in `allow_from` can run `/persona` (they are already trusted
with the full agent). If other people are in `allow_from` (family...), lock it:
`/persona owner me` (run it from your own account). After that only owners can use
`/persona` (`/persona owner list | remove <entry> | off`). While the lock is on, the
agent's `persona_admin` tool can only read (status, lists, profile); changes need the
command, because the tool cannot tell who is talking to the agent. An owner is a
`channel|sender id` pair, so your Telegram id does not make your WhatsApp an owner.

## Editing files by hand / reloading

`settings.json` and `exclude.json` are re-read by `/persona reload` and by the
bot's normal `/reload`. A typo in the JSON never switches the feature off: the
running values are kept and the problem is reported. `PROFILE.md`, `schedule.md`,
`PROFILE.learned.md` are read on every reply, so edits apply immediately.

## Safety design

* **Tools are enforced in code** (default: none). The persona agent's allowlist is
  `settings.tools ∩ {web_search, web_fetch, contact_memory, owner_schedule}`,
  minus a hard denylist (exec/shell, any file tool, cron, spawn/subagents, MCP,
  skills, send_file, message, anything about env/config/secrets). It is applied
  when the agent is built and cannot be widened by `AGENT.md` or settings.
  (`message` is deliberately not allowed: the engine sends the reply; a message
  tool could target other chats.)
* **Memory is per contact.** There is no shared `MEMORY.md`. `contact_memory`
  only touches the file of the current sender; the sender key is injected by
  code, the file name is a hash (no path traversal), 8 KB cap.
* **Fixed system prompt**, built in code from `PROFILE.md`; no identity, paths,
  OS or session details are added. Sessions are isolated per sender.
* **Messages from strangers are never parsed as commands.**
* **Your own phone messages to other people never reach the agent** while the
  persona is on (the self-chat still does). Otherwise, with your own number in
  `allow_from`, answering a stranger yourself would make the full agent reply to them.
* **Floods are bounded:** at most 30 messages per sender per wait, 50 chats waiting
  at once, and at most 4 x `max_input_chars` of text goes to the model.
* **A reply is never lost to a restart:** if WhatsApp is not connected yet when a
  pending reply is due, it is retried every 20 s (until `max_age_minutes`).
* **"typing..." is always switched off,** also when a reply is dropped by a guard.
* **If the persona agent cannot start** (for example the model name is not in
  `model_list`), nothing is sent, you get one notice per hour, and
  `/persona status` shows the reason.
* **Secrets:** values of credential-like keys in the config and environment are
  collected at start; any reply containing one (or a key-like string such as
  `sk-...`, `AIza...`, a Telegram bot token) is blocked and you are told.
  `/persona status` warns when `PROFILE.md` looks like it contains a key.
  The persona agent has no tool that can read env/config.
* **Cost / abuse:** per-sender and global hourly/daily caps, cooldown, input and
  output limits, duplicate-text guard, circuit breaker after repeated errors.
* **WhatsApp risk reduction:** never initiates a chat; direct chats only; paced
  sends with jitter and typing indicator; no identical text to many people;
  read receipts are not sent by the feature.

## Known limits

* Works only if the linked WhatsApp account is your own number.
* WhatsApp automation through whatsmeow is unofficial and may put the account at risk.
* If you answer from the phone while the bot is offline, the "owner replied"
  event can be missed; after a restart the bot may then answer a chat you already
  handled (items older than `max_age_minutes` are dropped).
* `history_window` maps to the agent's summarisation threshold (older turns are
  summarised), not a hard cut-off.
* The persona never claims to be human: when asked directly whether it is a bot it
  says you will reply personally. `disclosure_text` is off by default (your choice).
* Counters survive restarts, but the circuit breaker state does not.
* The persona directory (including stranger chat sessions and `samples.jsonl`) is
  inside the workspace, so it is part of workspace backups.
* With an empty `allow_from` everybody counts as "allowed", so nobody is a stranger
  and the persona never triggers. List the people who may use the full agent.
* Web pages fetched by the persona can contain hostile text; the prompt treats
  page content as data, but a cheap model can still be fooled. Remove `web_fetch`
  from `tools` if you want zero exposure.
