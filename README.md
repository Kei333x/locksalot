<p align="center"><img src="assets/locksalot-256.png" width="96" alt="Locksalot logo"></p>

# Locksalot

[![CI](https://github.com/Kei333x/locksalot/actions/workflows/ci.yml/badge.svg)](https://github.com/Kei333x/locksalot/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/Kei333x/locksalot)](https://github.com/Kei333x/locksalot/releases/latest)
[![License: MIT (code)](https://img.shields.io/badge/code%20license-MIT-blue.svg)](LICENSE)

*Sir Locksalot guards the wire: when the VPN drops, his visor comes down and nothing leaves.*

A minimal, privacy-focused BitTorrent client for Windows. It is inspired by
[webtor.io](https://github.com/webtor-io) and uses the same engine
([anacrolix/torrent](https://github.com/anacrolix/torrent)), but everything runs on your PC: no
remote server, no telemetry, no account. It is a single `Locksalot.exe` of about 19 MB with no installer;
the interface lives in a WebView2 window (already part of Windows 11).

![Locksalot with the VPN active: visor up, wire intact](assets/screenshot.png)

![Locksalot when the VPN drops: visor down, wire cut, downloads stopped](assets/screenshot-vpn-lost.png)

<sub>Demo data.</sub>

> Use it for legitimate content: Linux distributions, freely licensed works, your own files.
> A VPN and encryption protect your privacy; they do not make it legal to download protected material.

## Download

1. From the [Releases](https://github.com/Kei333x/locksalot/releases/latest) page, download
   `Locksalot-<version>-windows-amd64.zip` and extract it anywhere.
2. Check that the hash matches the one in `SHA256SUMS.txt` from the same release:

   ```powershell
   Get-FileHash .\Locksalot.exe -Algorithm SHA256
   ```

3. Run `Locksalot.exe`. The exe is not signed, so on first run Windows SmartScreen may show a
   warning ("More info" → "Run anyway"). That is why checking the hash is worth it; you can also
   [build it yourself](#building).

Requirements: 64-bit Windows 10 or 11 with the
[WebView2](https://developer.microsoft.com/microsoft-edge/webview2/) runtime (already included in
Windows 11). Videos the built-in player cannot play (MKV, AVI) need
[VLC](https://www.videolan.org/vlc/).

**Coming from SirThor?** Locksalot is the new name of the same app, from version 0.3.0. Exit SirThor
from its tray icon, then start `Locksalot.exe`: it takes over your settings and torrent list, and
your downloads stay where they are. See [Moving from SirThor](#moving-from-sirthor).

## First run

Until you save the settings once, Locksalot sends nothing: it opens **Settings** and waits.

1. If you use a VPN, pick its adapter under "Kill switch: VPN adapter" (if a VPN is
   carrying your traffic, it is preselected): from then on the app's traffic leaves only through that adapter. For a direct
   connection, choose none.
2. Tick "Never download without the VPN" if you want Locksalot to stay idle even before an adapter is
   chosen.
3. Click **Save**.
4. Add a magnet link or a `.torrent` file. The download starts on its own; click its name to
   see the files and choose which ones to download.
5. The eye icon shows your public IP address, as an IP-check service sees it: the same one the
   peers see.

## Features

- Adds torrents from magnet links, from `.torrent` files, or by dropping them on the window.
- Lets you choose which files to download and shows progress, speed, peers, time left and ratio.
- Pauses, resumes and removes torrents, with or without their files.
- **Streaming while downloading**: the built-in player for MP4/WebM/audio, VLC for MKV, AVI and the like.
- **VPN kill switch** (off until you set it up: pick the VPN's network adapter in the settings): all
  of Locksalot's torrent traffic (peers, trackers, web seeds, DHT, DNS) leaves only through the VPN
  adapter. If the VPN drops, it all stops. Other programs, VLC included, are not covered.
  "Never download without the VPN" blocks everything even before an adapter is chosen.
- **The bird tells you the state at a glance**, and the text next to it says the same in words: visor
  up on an intact wire, the VPN is active; visor down and wire cut, the VPN is missing and downloads
  are stopped; helm off under a clear sky, there is no VPN and your IP address is visible.
- **Eye icon** next to the network status: shows the public IP address the peers see, as
  reported by `api.ipify.org` (or `icanhazip.com` if the first does not answer). The request is sent
  only when you click, and the answer is reused for up to one minute, while the connection stays
  the same.
- Speed limits, download folder, port, incognito mode, clearing the history.
- Optional handling of `magnet:` links from the browser, always with a confirmation before adding.
- **Tray icon**: closing the window keeps the downloads running. To quit, use "Exit" in the icon's menu.
- **English or Italian**: pick the language at the top of the settings. It changes at once and is kept when you save.
- Light and dark theme, following Windows. Animations stop when Windows asks for reduced motion.

## Where data is stored

| What | Where |
|---|---|
| Downloaded files | `%USERPROFILE%\Downloads\Locksalot` (can be changed) |
| Settings, torrent list, piece state | `%LOCALAPPDATA%\Locksalot` |
| Window profile | `%LOCALAPPDATA%\Locksalot\wv2-*`, new on every start and deleted on exit |
| Registry (current user) | an entry that turns off Windows crash dumps for `Locksalot.exe`; the `magnet:` handler, if you enable it |

In incognito mode Locksalot keeps no history: the torrent list and the piece state stay in memory,
and turning it on also clears the history saved so far. Only the downloaded files and the settings
stay on disk (plus the registry entries above). While Locksalot is open its working files still exist (`instance.json`,
`running.lock`, the window profile): they are deleted on exit or, after an abnormal shutdown, on
the next start.

**Portable mode**: if there is a `Data` folder next to `Locksalot.exe`, the settings, the torrent
list and the window profile go there, and downloads go to `Downloads` next to the exe by default.
Just copy the folder, even to a USB stick; if you had chosen a download folder yourself, check it in
the settings after moving, because a saved path does not change on its own. Any folder named
`Data` next to the exe turns portable mode on.

### Moving from SirThor

On its first start Locksalot moves `%LOCALAPPDATA%\SirThor` to `%LOCALAPPDATA%\Locksalot`.

- If SirThor is still running, Locksalot asks you to exit it first.
- If the old folder cannot be moved, for example because another program holds it, Locksalot keeps
  using it where it is and tries again at the next start. It never starts without your VPN settings.
- A copy of the settings alone stays in the old folder, so that an old `SirThor.exe` started by mistake
  keeps the kill switch. Once you no longer use it, you can delete `%LOCALAPPDATA%\SirThor`.
- If you had never saved the settings, Locksalot asks you to do it once before connecting.
- The download folder does not change: if you never chose one, it stays `Downloads\SirThor`.
- If SirThor opened the browser's `magnet:` links, Locksalot takes over from it when it moves the folder.
- In portable mode, replace the exe: the `Data` folder is the same. If you use the `magnet:` option,
  turn it on again in Settings.

## Good to know

- **Network download folders (UNC, `\\server\...`) are refused.** If the chosen folder is one of
  these, Locksalot starts in an error state: pick a local folder or a mapped network drive (for
  example `Z:\`) in the settings.
- **The folder that contains `Locksalot.exe` is refused** as a download folder: a torrent could put files next to
  the program, settings included. A subfolder is fine.
- **An IP blocklist must be on a drive with a letter**, not on a network share.
- **Torrents without a name** (empty name or `-`) are saved under the name `unnamed_<hash>`.
- **Files that Explorer reads on its own** (`.lnk`, `.url`, `desktop.ini` and the like) are flagged
  as dangerous and start deselected. You can select them again. On disk they get a `.blocked`
  suffix, because a piece shared with a wanted file can bring them along: rename them to use them.
- **Files already in the download folder are left alone.** A new torrent whose files already
  exist there is refused, and so is one whose folder already holds other files, or that would write
  the files of another torrent in the list.
  Move or rename them, or choose another download folder. This also means that a torrent removed
  from the list cannot be added again on top of its completed files; unfinished `.part` files are
  checked and reused.
- **"Open .torrent" leaves a trace in Windows**, even in incognito mode: the Windows file dialog remembers
  the files chosen with it. Dropping the file on the window, or pasting a magnet link, does not.
- **Changing the download folder** does not move anything. The torrents in the list look for their files
  in the new folder: move the files there yourself, and make sure it holds nothing else with the same names.
- **Leaving incognito mode** removes from the list the torrents added while it was on (you are
  asked to confirm before saving). Files already downloaded stay on disk.
- **Piece size**: torrents with pieces smaller than 16 KiB or larger than 256 MiB are refused. A
  power of two is not required.
- **Damaged or unreadable settings**: a damaged file is set aside (`.corrupt`) when possible, and
  in both cases Locksalot starts with the VPN required: nothing leaves without a VPN until you review and save the settings.

## Security and privacy: current state

This table shows which defenses are already in the code and which are missing. The codes (V-, A-, and R-, P-, S- in
code comments) are the references used in the project's security analysis.

| Item | State | Where |
|---|---|---|
| V-01 Hostile file names (`..`, `C:`, ADS, CON, trailing dot, RTLO, collisions) | ✅ Done | `safepath.go` |
| V-01 Each torrent under its own name (even when it has none), a new torrent refused if its files already exist, if its folder holds other files or if they belong to another torrent in the list, also under its short 8.3 alias (`NAME~1`), zero-length files never overwritten if they already exist, network download folders (UNC, `\\?\`) and the program's own folder refused | ✅ Done | `torrentDirName`, `checkNothingThere`, `checkFolderIsOwn`, `checkOverlapLocked`, `checkZeroLengthTarget`, `checkDownloadRoot` |
| V-01 Junctions/symlinks in the folder | 🟡 Checked before the download, not on every open (a TOCTOU window remains) | `checkNoReparsePoints` |
| V-02 Kill switch: bind to the VPN IP + `IP_UNICAST_IF`, process DNS through the VPN, peer TCP dialer bound to the VPN, full block (DNS included) when the VPN is required but missing | ✅ Done. Fails closed even if the settings are corrupt or unreadable (file set aside as `.corrupt`, VPN required) and after the client stops: a retired network plan refuses new connections and further writes on the UDP sockets already open, and closes the tracker and webseed connections. On the very first start nothing leaves until the settings are saved once. The TCP listener is bound to the VPN address only: the library offers no way to set `IP_UNICAST_IF` on it | `netguard.go`, `engine.go` |
| V-02 Check that the VPN is Windows' default route (`GetBestInterfaceEx`) | ✅ Warning in the interface (the app's traffic stays bound to the VPN anyway) | `networkWarning` |
| V-02 WFP filters (system-wide kill switch, covering VLC too) | ❌ To do: needs administrator privileges. Meanwhile VLC is given only files whose content starts like audio or video: a playlist disguised as a film, or an MP4 that only points to another address, would make it contact other servers outside the VPN. It receives only bytes that passed the hash check. A streaming address copied by hand is not checked | `checkMedia` |
| V-03 Local server: exact Host, Origin/Sec-Fetch, API token, HMAC-signed streaming URLs, check that the process belongs to the same Windows user | ✅ Done (the user check is repeated on every TCP connection, not per port). The file with the token cannot be read by low-integrity (sandboxed) programs of the same user | `server.go`, `winapi.go` |
| V-04 SSRF/LAN: IP blocklist for peers and DHT, filter on HTTP/UDP trackers and webseeds; with the VPN the peer TCP dialer also refuses loopback, LAN, 169.254/16, 100.64/10, multicast and IPv6 on its own (LAN and link-local only with "Allow peers on your local network") | ✅ Done. The filter also covers the uTP and DHT socket, and the peers named in a magnet link | `netguard.go` (`peerAddrAllowed`) |
| V-05 DLL planting (`SetDefaultDllDirectories`) | ✅ Done | `hardenProcess` |
| V-06 Per-session WebView2 profile, caches disabled, background networking, component updates, pings, SmartScreen, crash reports and proxy search turned off by command-line flags | ✅ Done (the minimum runtime version is not checked, and neither is the runtime's own traffic: it does not go through the kill switch) | `main.go` |
| V-07 State kept outside the download folder, in memory in incognito mode | ✅ Done. A damaged `torrents.json` is not overwritten: it stays next to the new one, with a `.corrupt` suffix, until the history is cleared. Removing a torrent also deletes its piece state | `engine.go` |
| V-08 No native bridge: the UI talks only HTTP with a token; the token is injected only into our own origin | 🟡 go-webview2 does not expose `NavigationStarting`: external navigation is blocked only by CSP and JS | `main.go`, `ui/app.js` |
| V-09 IPv4 only in every bind and, with the VPN, in the resolver, warning if Teredo/6to4/ISATAP is active | ✅ Done | `netguard.go`, `networkWarning` |
| V-10 UI served from an in-memory virtual host instead of localhost | ❌ Not done, by design: the UI is served from a protected 127.0.0.1 | |
| V-11 Generic identity, random port, no public IP announced | ✅ Done (set by hand, without the library's `AnonymousMode`) | `engine.go` |
| V-12 Mandatory encryption | ✅ Optional (default "Preferred") | settings |
| V-13 Limits against "torrent bombs"; metadata is validated before the storage creates files; pieces from 16 KiB to 256 MiB, not necessarily a power of two | ✅ Done | `validateInfo`, `validatingStorage` |
| V-14 Single instance (per-user mutex) + magnets forwarded through the API with token + confirmation; a second launch without a magnet brings the window to the front (`/api/raise`) and waits for an instance that is closing | ✅ Done | `main.go` |
| V-15 Mark of the Web on every completed, non-empty file; files that Explorer reads on its own (`.lnk`, `.url`, `.scf`, `.library-ms`, `desktop.ini`...) are flagged DANGEROUS, start deselected and are saved with a `.blocked` suffix | ✅ Done | `writeMarkOfTheWeb` |
| V-16 Folder not indexed, Explorer opened without ShellExecute; VLC started without network metadata lookups or recent-files list | ✅ Done | `winapi.go` |
| V-17 No WER dumps, no tracebacks, `recover` in the app's goroutines; with `GOPPROF` set the app does not start (the library would open pprof without authentication) | ✅ Done | `hardenProcess`, `recoverQuiet` |
| V-18 Data verification after an abnormal shutdown: one torrent at a time, uploads and Mark of the Web held until it ends, marker removed only when every check is finished | ✅ Done | `engine.go` (`verifyWorker`) |
| V-19 "Add as private" for magnets | ❌ To do | |
| V-20 Code signing of the exe | ❌ Not signed | |
| V-21 Deletion with retries if an antivirus holds the file | 🟡 Done for removal; quarantine is not detected | `removeWithRetry` |
| V-22 `.part` files until completion | ✅ Library default (sparse files not set) | |
| Clean shutdown on Windows logoff or shutdown (`WM_QUERYENDSESSION`/`WM_ENDSESSION`): `running.lock` and `instance.json` (with the token) are not left on disk; the WebView2 profile is deleted if the browser process has already let go of it, otherwise at the next start | ✅ Done | `main.go` |
| Dependencies: anacrolix/torrent v1.66.2 (with otel updated), x/net v0.64.0, Go 1.27.5 | ✅ Done. `govulncheck` finds no vulnerabilities (GO-2026-7037, 7038, 7039, 7049, 7051 and 7052 fixed by go1.27.5 and x/net v0.64.0) | `go.mod` |
| A-05 Tray icon: the X hides to the tray, "Open Locksalot" / "Exit" menu, icon restored if Explorer restarts | ✅ Done | `tray.go` |

**Tests and CI.** 121 tests written with the standard `testing` package alone, no test framework (coverage about 59%),
including the seed cases of the fuzz targets (`FuzzSanitizeComponent`, `FuzzSafeRelPath`,
`FuzzParseMagnet`, `FuzzValidHash`). The tests also check that every text of the interface and
every message has an Italian translation. The interface has no other automated tests and must be tested by
hand. The GitHub Actions CI (`.github/workflows/ci.yml`, on `windows-latest`, actions pinned to
the commit SHA, read-only permissions) runs: `go mod tidy` with no differences, `go vet`, the
tests with `-shuffle=on` and coverage, a build with the same flags as `build.ps1`; the tests with
`-race`; `govulncheck` at a pinned version. It uploads nothing to third parties. Dependabot checks
`go.mod` and the actions every week.

## Building

You need Go 1.27.5 or later (`go.mod` requires it). CGO is not needed.

```powershell
.\build.ps1          # vet + test + build -> build\Locksalot.exe (stops at the first error)
```

or by hand:

```powershell
cd app
$env:CGO_ENABLED = "0"; $env:GOOS = "windows"; $env:GOARCH = "amd64"
go test ./...
go build -trimpath -buildvcs=false -ldflags "-H windowsgui -s -w" -o ..\build\Locksalot.exe .
```

The build is reproducible: with the Go version in `go.mod` and the same commit, the SHA-256 is the one
published with the release.

For debugging: `$env:LOCKSALOT_DEBUG = "1"` enables the window's developer tools and
`GET /api/debug` (the client's internal state).

## Layout

```
app/
  main.go       start-up, single instance, WebView2 window
  engine.go     engine: client, torrents, kill switch, seeding, state
  netguard.go   network rules: public IPs, VPN, DNS, dialer
  safepath.go   safe names and paths, limits, file types
  server.go     local server on 127.0.0.1: UI, API, streaming
  settings.go   settings and persistence
  winapi.go     Windows functions (folders, VLC, registry, MotW, SID)
  tray.go       tray icon, hide to tray, Open/Exit menu
  lang.go       interface language, Italian texts drawn by Windows (tray, message boxes)
  rsrc_windows_amd64.syso   icon, version information and manifest embedded in the exe
  ui/           interface (HTML/CSS/JS, no inline scripts), the bird (bird.js),
                the Italian texts (it.js)
assets/         .ico icon, logo (SVG and PNGs) and the screenshots
tools/          generators for the logo (mkicon) and the third-party notices (notices), and the
                resource configuration (winres): see tools/README.md
```

## Reporting a security issue

See [SECURITY.md](SECURITY.md): vulnerabilities are reported privately, not in a public issue.

## License

Locksalot's code is released under the [MIT](LICENSE) license. **The name Locksalot, the character Sir
Locksalot, the logo and the icon are not**: all rights reserved, see [BRAND.md](BRAND.md) for what you may do
with them. If you publish a modified version, give it another name and another icon.

The executable includes third-party
libraries under their own licenses (MIT, BSD, ISC, Apache-2.0 and MPL-2.0, anacrolix/torrent among
them): the full list, the license texts and the links to the sources are in
[`THIRD-PARTY-NOTICES.txt`](THIRD-PARTY-NOTICES.txt), which is also included in every release.
Locksalot is provided as is, without warranty of any kind.
