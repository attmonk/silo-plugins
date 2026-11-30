# Shared Live TV media code

ATTMonk Live TV plugins use these packages for guarded source fetching,
codec-preserving relay, GPU compatibility sessions, and viewer-owned rewind.
The code has no Silo RPC dependency; plugins keep their own source resolution,
account reservations, UI routes, and recorder integration.

- `httpclient`: dial-time destination checks, provider error redaction, and
  bounded connection pools that never mix different destination allowlists.
- `transcode`: authenticated-viewer session capabilities, streaming relay,
  startup fallback, and GPU-only H.264/AAC HLS conversion. Two advisory GPU
  slots are shared across plugin processes in the same container. Process
  termination releases the slots; Linux also kills orphaned encoder children.
- `transcode` also serves **file sessions** for movies and episodes (`StartFile`).
  The browser plays a seekable relay path natively; the provider URL, which can
  embed account credentials, never leaves the plugin process. See below.
- `rewind`: keyframe-aligned H.264 MPEG-TS buffering and viewer-bound leases.
  Optional release callbacks return tuner/account reservations on stop/expiry.

Relay clients must already enforce the source's destination policy. A plugin
must expose media through authenticated routes, validate each viewer with
`RelayURL` or `Media`, and retain relative HLS asset references under its own
installation URL. Source and account selection stay outside this library.

## File relay (movies and episodes)

File mode is off unless the plugin opts in with `web.Config.FileAllowed`, which
says which inputs may be played as files. Without it, a `"mode": "file"` start
returns 409, so a live-only plugin never gives a live channel a long file lease.

`POST <prefix>/api/media/start` accepts `"mode": "file"` (not combinable with
`rewind`). It resolves the input through the plugin's `Resolve` as for live,
which can read the requested mode with `web.Mode(ctx)`, and returns the same
`<prefix>/relay/media?session_id=…&resource=input` path, with `"mode": "file"`.
Without `file`, behaviour is unchanged. A request whose body makes no progress
for 60 seconds is ended so a stalled provider can't hold a slot.

- The session survives any number of sequential and overlapping requests (a seek
  aborts one stream and opens another). It ends on `/api/media/stop` or when its
  lease lapses: `web.Config.FileLeaseTTL`, default `transcode.DefaultFileLeaseTTL`
  (10 minutes), renewed by each request, by bytes flowing, and by
  `/api/media/status`, which also calls `Input.Heartbeat`. `Input.Release` runs
  once when the session ends.
- Each request forwards `Range` upstream through the `Input.Client` you supply,
  so its destination guard applies. It passes status 200/206, `Content-Length`,
  `Content-Range`, `Accept-Ranges` and a `Content-Type` from a video allow-list;
  every other upstream header is dropped. A type outside the list is replaced by
  `transcode.FileContentType(Input.Container)` (`mp4`, `m4v`, `webm`, `mkv`,
  `mov`, `ts`, `avi`), else `application/octet-stream`. `Input.Fallback` is not
  used for files.
- `GET` and `HEAD` are served; `HEAD` is allowed on `/relay/media` for file
  sessions only. At most four upstream requests run at once per session
  (`FileOptions.MaxConcurrent`); extra requests wait briefly, then get 429.
- Upstream 416, 429 and 503 remain visible, with validated `Content-Range` or
  `Retry-After` hints. Missing files return 404; other failures return 502.
  Provider error bodies and unrelated headers are never forwarded.
- File sessions count against the same `MaxSessions` and `MaxPerViewer` limits as
  live relays, and the admin cache clear does not end them.
- Browser: `new SiloLiveMedia(options).playFile(itemId)` starts a file session and
  sets `video.src`, with no hls.js or mpegts. The 20 s status poll doubles as the
  lease heartbeat, including while paused; a failed poll is ignored and only a
  404 or 409 ends playback. `stop()` tears it down.
