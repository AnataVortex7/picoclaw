# Deploying this branch: how to be sure the NEW code is what runs

Pushing source code does **not** change a running bot. The bot only changes when
the *binary* it runs is rebuilt from the new source and restarted. If, after a
deploy, `/persona` does nothing, the agent does not know about `persona_admin`,
and WhatsApp images are not seen, the server is still running an old binary.

## 1. Check which build runs (30 seconds)

Send this to the bot (Telegram, or WhatsApp self-chat):

    /persona diag

* A reply with `Persona diagnostics`, `Build: ...` and
  `Features in this build: whatsapp-media, whatsapp-persona-hooks` = new code runs.
* Anything else (the model answers like a normal chat, "unknown command", no
  `Build:` line) = OLD binary. Fix the deployment (section 2).

Without chat access, look in the logs (the `/log` command sends them) for these lines
(they are printed at start-up):

    persona feature initialised
    WhatsApp channel up: media receive/send + persona hooks active

If neither line exists, the new code is not in the running binary.

## 2. Get a build that contains this branch

`.github/workflows/hermes-build.yml` builds the branch on every push to `hermes`
(and by hand: GitHub -> Actions -> hermes-build -> Run workflow) with the exact
tags `goolm,stdjson,whatsapp_native` and `CGO_ENABLED=0`, runs the new tests, and
publishes the result as the release `hermes-latest`:

    https://github.com/<owner>/<repo>/releases/download/hermes-latest/picoclaw-linux-amd64
    https://github.com/<owner>/<repo>/releases/download/hermes-latest/picoclaw-linux-arm64

The "Build:" value shown by `/persona diag` is `hermes-persona-<commit>`.

Make the host use it, whichever way it gets its binary today:

* **Host downloads a release binary** (upstream `sipeed/picoclaw`, an older
  release, a cached copy): point it at the URL above (or copy the file over the old
  binary), then restart. An upstream release never contains this branch.
* **Docker/HF Space builds from source:** rebuild WITHOUT cache and make sure the
  build clones/copies the `hermes` branch (not `main`), uses
  `CGO_ENABLED=0 go build -tags goolm,stdjson,whatsapp_native ./cmd/picoclaw`, and
  that the container is restarted afterwards.
* **Local build:** `make build-whatsapp-native` (or the `go build` line above).

Then run `/persona diag` again and check that `Build:` changed.

## 3. After the new binary runs

* `/persona diag` -> the folder must say `writable: yes`.
* On a free host whose disk is wiped on restart, `<workspace>/persona/` is only
  kept if the host restores the workspace (backup/restore); otherwise settings,
  PROFILE.md and the exclude list start empty after every restart.
* `/persona on` needs `PROFILE.md` (paste it: `/persona profile set <text>`), a model
  from `model_list` (`/persona set model <name>`), and people in `allow_from`
  (an empty `allow_from` means everybody is allowed, so nobody is a stranger).
* `allow_from` entries must be WhatsApp ids such as `919876543210@s.whatsapp.net`
  (a bare number does not match). A person listed by phone number is also
  recognised when WhatsApp delivers them as a LID.
* WhatsApp images: the agent receives `[image: photo]` plus the file as
  `[image:/path]` and opens it with its `load_image` tool, like on Telegram, so the
  model in use must support images.
