# WhatsApp: images, files, voice and video

The native WhatsApp channel handles attachments like the Telegram channel does.

## Incoming (allowed senders only)

| WhatsApp message | What the agent gets |
|---|---|
| photo (+caption) | the image file in the media store, text = caption + `[image: photo]` |
| video (+caption) | the video file, `[video]` |
| voice note | the audio file, `[voice]` (speech-to-text picks it up if ASR is configured) |
| audio file | the audio file, `[audio]` |
| document (PDF, DOCX, XLSX, ...) | the file with its original name, `[file: name]` |
| sticker | `[sticker]` only (not downloaded) |

* Downloads run in the background, off WhatsApp's single event loop, so a big
  video never delays other incoming messages. Messages of the same chat are still
  delivered in order (photo first, then the question about it).
* Files are streamed to disk (no full-file buffer in RAM). Limit: 25 MB per file;
  bigger ones are reported to the agent as `[image: could not be downloaded: ...]`.
* Attachments from senders that are NOT in `allow_from` are never downloaded.
  (With the persona feature on, a stranger's photo only gets the optional one-time
  "text only" line.)

## Outgoing

The agent's `send_file`, image and TTS tools now work on WhatsApp (the channel
implements `SendMedia`): images, videos, voice notes (`audio/ogg` is sent as a
voice note), audio files and documents, with captions and file names.

* Up to 64 MB per file. Photos/videos/audio above 16 MB, or in a format WhatsApp
  cannot show inline, are sent as documents instead of failing.
* Audio has no caption in WhatsApp: the caption is sent as a separate text message.

## Safety

* The bot's own messages (text and media) come back from WhatsApp as "sent by me"
  events. They are recognised by message id and ignored, so the agent can never
  trigger itself, even when your own number is in `allow_from`.
