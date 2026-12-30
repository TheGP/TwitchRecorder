# TwitchRecorder

[Download Twitch Listener 0.9 for Android](https://github.com/TheGP/TwitchRecorder/releases/download/android-v0.9/TwitchListener.apk) · [Setup and upgrade instructions](android/README.md)

One repository with four independent parts:

- `android/` — Android 8+ player for Google Drive recordings with optional offline playback.
- `recorder/` — Go app that checks Twitch and records live channels on the Linux server.
- `transfer/` — Windows/macOS task that copies completed recordings to a local folder.
- `listener/` — local Windows/macOS web app for playing files and tracking watched status.

The root `.env`, `recordings/`, `deploy.sh`, and `package.json` remain at the repository root so the running server's PM2 working directory and recording paths do not change.

## Recorder on Linux

Requires Go, Node.js/npm, PM2, and Streamlink. Install Streamlink using the [official instructions](https://streamlink.github.io/install). The app and deployment stop with an error when Streamlink is missing; they do not install system packages.

Copy `.env.example` to `.env` and set `BOT_LOGIN` and `BOT_OAUTH`. The OAuth token must be a Twitch user access token for `BOT_LOGIN`. The app validates it to discover its Client ID, then uses both values to call Get Streams. `.env` is ignored by Git. Restrict access to it on the server (`chmod 600 .env`).

Set `CHAT_OAUTH` to a Twitch user token with the `chat:read` scope. The recorder validates it at startup and records Twitch IRC chat alongside every active Streamlink recording. Keep this token private in `.env`.

Set `DEVELOPER_TELEGRAM_BOT_TOKEN` and `DEVELOPER_TELEGRAM_CHAT_ID` in `.env` for disk alerts. The app checks free space on the filesystem containing `OUTPUT_DIR` immediately and every minute. Below 1.5 GB (1,500,000,000 bytes), it sends one Telegram alert; a failed send is retried at the next check. Once free space rises to at least 1.5 GB, a later drop can trigger a new alert.

If the server cannot reach Telegram directly, set `TELEGRAM_PROXY_URL` in `.env`, for example `socks5h://user:password@proxy.example:1080`. HTTP, HTTPS, and SOCKS5 proxies are supported. URL-encode any special characters in the username or password. This proxy applies only to Telegram alerts; Twitch API, chat, and Streamlink keep their existing network settings. Keep proxy credentials in the ignored `.env` file, not in Git.

Before starting each recording, the recorder checks free disk space again. Below 1 GB (1,000,000,000 bytes), it skips new media and chat recordings. Active recordings continue below 1 GB: their space is checked every second, and Streamlink is stopped only below 100 MB (100,000,000 bytes). Streamlink receives an interrupt to flush its output; if it does not exit within five seconds, it is killed. Nonempty captured media and its chat sidecar are finalized normally. Failed disk checks block new recordings, but active recordings keep running and retry the check. New recordings resume on a later channel poll once at least 1 GB is free. These checks do not depend on Telegram availability. A separate critical Telegram warning is sent at the next alert check, even if the 1.5 GB warning was already sent. Critical warnings are deduplicated until space recovers to at least 1 GB; failed sends are retried on the next alert check.

Set `CHANNEL_LOGINS` to comma-separated `username:quality` entries, for example `CHANNEL_LOGINS=n_y_x_official:audio_only,bcomplex_matia:best`. Each quality is passed as the Streamlink stream selector; `best`, `audio_only`, and names such as `720p60` are supported when available. A username without `:quality` defaults to `audio_only`. Repeating a username with different qualities is an error. The old `CHANNEL_LOGIN` setting still works when `CHANNEL_LOGINS` is unset. If neither is set, the app monitors `n_y_x_official` at `audio_only`.

`OUTPUT_DIR` and `POLL_SECONDS` are optional. Recordings use the channel and server-local start date in their filenames, for example `india-2024-09-09.ts`. If that file already exists, the next recording uses `india-2024-09-09-2.ts`. Streamlink writes to `.ts.part` while recording; chat is written concurrently to the matching `.chat.jsonl.part`. After Streamlink exits, the app finalizes a nonempty media file and its chat sidecar as `.ts` and `.chat.jsonl`. Chat reconnects independently with backoff and never stops the media recording. Each JSON line contains the playback offset, Twitch and receive timestamps, username, display name, text, message ID, badges, color, moderator status, and subscriber status. Capture starts when the recorder detects the stream; Twitch does not provide earlier chat history. Orphaned `.part` files are left for manual recovery after a crash. The app keeps daily sequence numbers in `OUTPUT_DIR/.recording-state` so moving finished files off the server does not reuse their names.

Run a bounded chat-only integration test without starting Streamlink:

```bash
go run ./recorder -chat-test tkkttony -chat-test-duration 60s -chat-test-output /tmp/tkkttony.chat.jsonl
```

The app checks `.env` every 5 seconds. After a change remains stable for two checks, it waits until all active Streamlink recordings finish, then exits for PM2 to restart it with the new settings. A continuously running recording can delay the restart indefinitely.

From the repository root:

```bash
npm run deploy
pm2 logs twitch-recorder
```

Deployment builds `./recorder` into the root `twitch-recorder` binary, starts or restarts PM2 with a ten-second shutdown allowance, and saves the PM2 process list. Run `pm2 startup` once on the server for reboot startup.

## Transfer to Windows

The Windows computer needs SSH access to `root@reviewer`. Copy `transfer/transfer-config.example.json` to `transfer/transfer-config.json` and set `destination` to a folder such as `F:\\DJ` (JSON backslashes must be escaped). The config is ignored by Git and is read on every run.

Run `transfer/transfer-recordings.ps1 -DryRun` to inspect completed `.ts` files. Run `transfer/register-transfer-task.ps1` to install the `TwitchRecorderTransfer` task. It runs every two hours and at Windows startup; missed runs are retried when the computer is available. The task uses this Windows user's SSH key. Its log is `transfer/transfer.log`.

The transfer ignores `.part` files. For each completed `.ts`, it transfers the matching `.chat.jsonl` first when present, then transfers the media. Every file is downloaded to a temporary name, checked with SHA-256, renamed locally, and removed from the server only if its hash still matches. A mismatch leaves both copies for inspection. Historical recordings without chat sidecars still transfer normally. Run `transfer/transfer-recordings.ps1` manually for an immediate transfer.

## Google Drive archive

Install rclone on the computer running the listener and authorize a private Google Drive remote under the same user account as the listener. Set `archive_remote` in `listener/config.json` to a dedicated folder such as `gdrive:TwitchRecorder`. The listener creates the folder when it is missing. It checks the archive at startup and then hourly, copies completed recordings and chat sidecars, and keeps archived recordings in the same player library. The cloud icon identifies recordings stored only on Drive. **Download** restores the recording and its chat to the local library and keeps that copy local for at least seven days.

Set `archive_evict` to `true` to reclaim local space automatically. The listener keeps the last seven days of recordings and enough of the newest older recordings to retain at least 10 GB locally when the library is that large. It also keeps favorites. Each pass prioritizes watched recordings, then older recordings. The first pass moves up to 10 GB of eligible media. Subsequent passes can move a larger recording on its own. Automatic moves and **Remove local copy** require playable media on Drive and matching checksums for the media and any local chat sidecar. Watched status, progress, favorites, and bookmarks stay with the original library entry.

### Drive playback

With a Google Drive remote pointing at `TwitchRecorder` in My Drive, the listener automatically syncs playback positions, watched flags, favorites and bookmarks about every 30 seconds. Each installation writes one private history snapshot named `TwitchListener-v1-*.json` in My Drive. Keep the same Drive account configured. Changing the remote account can copy local history to that account. Update each desktop listener separately. The phone can play and save changes while the desktop is off.

The listener starts a private, read-only `rclone serve http` process on a random loopback port when needed. A catalog change starts a new process on demand while existing streams finish on the previous one. Shutdown waits up to two seconds for the processes to exit.

For files up to 512 KiB, FFprobe and FFmpeg share a temporary copy. For larger fragmented MP4 audio and MPEG-TS recordings, the listener samples the beginning and end. It requests both in parallel for recognized formats. For unfamiliar recordings, the end request starts after two seconds if the header is still pending and is canceled if unnecessary. If samples are misaligned or decoding fails, FFmpeg can read the original recording through the proxy.

### Verification and cleanup

The listener checks sample and proxy response lengths and byte ranges against the Drive catalog. It checks the MD5 when available for complete small files and fragmented audio samples that expand to the full recording. Before local removal, FFmpeg must decode a sample from every track the player uses. The full local recording and any local chat must match the Drive checksums.

A failed playback check keeps local files and delays automatic removal of that recording for at least an hour. Cleanup alternates between new candidates and overdue retries when both queues have work. A failed Drive listing leaves the last known library visible with a warning.

### Caching and retries

Requests for the same revision share a metadata check. Successful catalog refreshes discard obsolete playback information and format hints. The optional `archive-formats.json` cache beside the config stores scheduling hints by checksum and size. A failed fallback clears the hint so the next check reads the header again. Canceling playback preserves the hint. Hints never replace verification. Failed cache writes retry after one second with exponential backoff capped at one minute. Shutdown waits up to two seconds for an active save.

Playback checks share a 75-second deadline. Each sample gets up to 22 seconds on the first attempt, 24 on the second, and the remaining time on the third, subject to network timeouts. The proxy reserves time for a retry when FFprobe or FFmpeg is waiting for response headers. Fragmented audio seeks share a 45-second setup budget across the initial request and retry. After setup, stalled reads time out after 45 seconds. Continuous playback has no time limit.

Up to two different recordings can be downloaded at once. If both slots are busy, retry after one finishes.

## Listener on Windows

The listener is a small Go web server bound to `127.0.0.1` by default. It reads completed `.ts` files from the configured folder, plays AAC audio and H.264/AAC video using FFmpeg, and stores watched status and playback positions in the ignored `listener/state.json`. It does not keep converted copies of the recordings. Playback controls include seeking, volume, and fullscreen for video. Recordings with a chat sidecar have a Chat button; the panel shows messages up to the current playback position and follows playback or seeking. Click a video to play or pause it, and double-click to toggle fullscreen. Recordings resume where you left off, including recordings marked watched; positions are saved during playback, on pause, and when the tab closes. The browser also saves the open recording, its current position, playback state, volume, search, filter, and sort in `localStorage`, restoring them after a reload. Browsers may require a click on Play before audio or video can resume. A recording is marked watched when playback reaches the end and starts the next unwatched recording in the current order, while keeping its final position. Interrupted streams retry from the last listening position, and each recording has a versioned browser-local position backup if a progress save fails. Older device backups cannot replace newer server progress. Progress saves are sent immediately, including when the page closes; the server rejects delayed or stale writes. If another device has saved newer progress, reload the player before continuing to save from the older tab. Playback stops when no unwatched item remains after it. You can also mark one or selected files watched or unwatched, or mark the whole library watched. Each file has a delete button that asks for confirmation before permanently removing that local copy, its saved status, bookmarks, and its matching chat sidecar.

To listen while recordings are in progress, set `LIVE_LISTEN_PORT=8788` in the recorder's `.env` and set `"live_recorder_port": 8788` in the listener config. Restart the listener after changing its config. The recorder applies its config after its active recordings finish and PM2 restarts it. If the listener runs on another machine, open a tunnel from that machine and leave it running:

```bash
ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:8788:127.0.0.1:8788 root@reviewer
```

The same list shows active recordings with a **Live** label. Click the row to join near the current position. Pause stops the feed and Play rejoins it. Use **Bookmark live now** to save an approximate timestamp from the recorder’s start time. Live bookmarks can be removed while the recording is active and become jump points when the completed file reaches the library. Seeking and chat are available with the completed file. Click **Refresh** to update immediately, or wait for the next automatic refresh.

Use the back/forward buttons to skip 30 seconds while keeping playback paused or playing. To save a song or moment, optionally enter a note and click **Bookmark this moment**. Bookmarks appear as gold timeline dots and timestamp buttons below the player; click either to jump there, or click the bookmark's **×** to remove it. Bookmarks survive watched-status changes and reloads, and are shared by laptop and phone through `listener/state.json`.

Chat displays Unicode emoji plus native Twitch, BetterTTV, FrankerFaceZ, and 7TV emote images, including animations. No browser extension is required. The browser loads public catalogs from IVR, BetterTTV, FrankerFaceZ, and 7TV and images from their providers' CDNs; chat messages and bookmark notes are not sent to those services. Older recordings resolve emote names using current catalogs, so removed or renamed historical emotes may remain text. New chat captures preserve Twitch's emote IDs and channel ID for exact native-emote rendering. If a catalog or image is unavailable, chat falls back to text. Run `npm ci && npm test` for player interaction tests and `go test ./...` for Go tests.

Requires Go, FFmpeg, and FFprobe on the Windows user's `PATH`. FFmpeg can be installed with `scoop install ffmpeg`. Copy `listener/config.example.json` to `listener/config.json` and set `media_dir` and `listen_addr`. The default config points to `F:\\DJ` and `127.0.0.1:8787`. When changing the transfer destination, also change the listener's `media_dir`.

To play from a phone on the same trusted Wi-Fi, add `"lan_listen_addr": "192.168.1.10:8787"` to `listener/config.json`, using the computer's current private LAN IP, and restart the listener. The laptop URL stays available; open the LAN address on the phone. The computer must remain awake. Without password configuration, LAN access shares the whole player, including saved status and file management, with devices on that network. Public IPs and wildcard binds are rejected. If the computer's LAN IP changes, update this setting before restarting.

For password-protected network access, add `lan_password_hash` (a bcrypt hash, not the password), `lan_cert_file`, and `lan_key_file` to the ignored listener config. Certificate and key paths must identify PEM files on this computer. The network URL then uses **HTTPS** and prompts for username `listener` and the configured password; all pages, chat, media, and API actions are protected. Local access through `http://127.0.0.1:8787` remains password-free. A successful login issues a secure, HTTP-only, same-site session cookie valid for eight hours; restarting the listener invalidates sessions. Incorrect login attempts are limited to five per minute per client address. Keep the ignored config readable only by your account, and keep private keys outside the repository. A self-signed certificate requires verification and acceptance on the phone's first visit. Remove `lan_listen_addr` and restart to disable all network access.

Audio recordings show the channel's Twitch profile picture when its public page provides one. The listener caches the image URL for a day and shows a music icon if the picture is unavailable.
Historical `nyx-*.ts` audio recordings use the `n_y_x_official` picture.

Click the star in the player or a recording row to favorite it. Favorites are saved in `listener/state.json`, remain starred after being marked watched, and appear in the Favorites filter. The listener blocks deletion of starred recordings and their chat sidecars until you remove the star. This protection applies to deletion through the listener; other programs can still remove files from the media folder.

Run `listener/install.ps1` from PowerShell. It builds the listener, installs the `TwitchListener` scheduled task for this user's logon, and starts it immediately. Open [http://127.0.0.1:8787](http://127.0.0.1:8787) and pin that tab if desired. The task runs while this Windows user is logged in and restarts after failures. Run the install script again after code changes. Logs are in `listener/listener.log`.

Run `go test ./...` from the repository root to test both Go apps.

## macOS: automatic sync and player

The Go player runs natively on Apple Silicon and Intel Macs. File sync uses the same PowerShell script on Windows and macOS, including SHA-256 checks, temporary downloads, chat sidecars, and protection against overlapping runs. PowerShell only runs during a sync; the player remains a Go process.

Install the dependencies with Homebrew:

```bash
brew install go ffmpeg powershell
```

[PowerShell installation options](https://learn.microsoft.com/en-us/powershell/scripting/install/install-powershell-on-macos) are also available from Microsoft.

Clone this repository on the Mac. Configure SSH key access to the recorder server, including the `reviewer` SSH alias on that Mac, or replace `root@reviewer` below with your server address. Connect manually once to verify its host key; automated transfers require a known host and passwordless SSH access.

From the repository folder, as your normal logged-in user (without `sudo`):

```bash
ssh root@reviewer true
pwsh -NoProfile -File ./macos/install.ps1 -Destination "$HOME/Music/Twitch" -Remote root@reviewer
```

Use a mounted external disk by passing a path such as `-Destination "/Volumes/Backup/DJ"`. The installer sets the same folder in `transfer/transfer-config.json` and `listener/config.json`. Without `-Destination`, it preserves the existing configured folder or defaults to `~/Music/Twitch`. Both config files remain ignored by Git. The transfer config also accepts `remote` and `remote_dir`; command-line overrides take precedence. When changing the folder later, rerun the installer with `-Destination` so both apps agree.

The installer builds the player for the current Mac, verifies its health, and registers two per-user [launch agents](https://developer.apple.com/library/archive/documentation/MacOSX/Conceptual/BPSystemStartup/Chapters/CreatingLaunchdJobs.html) in `~/Library/LaunchAgents`:

- `com.twitchrecorder.listener`: starts at login and restarts after failure.
- `com.twitchrecorder.transfer`: syncs immediately, at login, and every two hours while the Mac is awake and the user is logged in. It does not wake the computer. A sync already running is left alone when reinstalling; rerun the installer after it finishes.

Open [http://127.0.0.1:8787](http://127.0.0.1:8787) in your browser. The same player features, including favorites, watched status, and saved progress, are available on both platforms. Each installation keeps its own `listener/state.json`; playback state is not synchronized between computers.

Trigger a sync immediately, without interrupting an existing run:

```bash
launchctl kickstart "gui/$(id -u)/com.twitchrecorder.transfer"
```

Preview the files to transfer:

```bash
pwsh -NoProfile -File ./transfer/transfer-recordings.ps1 -DryRun
```

Check job status with `launchctl print "gui/$(id -u)/com.twitchrecorder.listener"` or the corresponding transfer label. Application logs remain in `listener/listener.log` and `transfer/transfer.log`; launch-agent output is captured in each folder's `launch-agent.stdout.log` and `launch-agent.stderr.log`. Keep the repository at the same path, or rerun the installer after moving it. macOS may ask for file access when using protected folders or removable disks.

**The sync moves files off the server.** If Windows and macOS both sync, a recording normally goes to whichever computer downloads it first. This is not a mirror that puts every recording on both computers. Configure the same shared destination if both should read the same library.

`go test ./...` also runs the transfer integration tests with simulated SSH/SCP and the launch-agent XML tests when PowerShell is available. No test connects to the recorder server.
