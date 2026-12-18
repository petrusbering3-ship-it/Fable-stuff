# PC Activity

A Windows app that logs what happens on your PC and shows it in a live dashboard. It records commands you run, settings that change, programs you open and much more. Claude Code is one of its sources.

## Use it

1. Run `PCActivity.exe`. It starts in the tray (the `>_` icon by the clock) and opens the dashboard.
2. Click **Monitoring** in the top bar to choose what's logged. Turn on **Start with Windows** so nothing is missed after a restart.
3. Optionally click **Run as admin…** there. As administrator it also logs failed sign-ins, user account changes and the Security event log.

Closing the dashboard window doesn't stop logging. Open it again from the tray icon, or by running the exe again. To stop, click **Stop** in the dashboard or **Quit** in the tray menu. **Pause logging** (in the tray menu or under Monitoring) stops recording without quitting.

## What it logs

| Monitor | What it records |
| --- | --- |
| Terminal commands | Every command typed in PowerShell, Windows Terminal, VS Code's terminal, Git Bash and WSL. `cmd /c` and `powershell -Command` runs are caught from the program list. Encoded PowerShell commands are decoded and flagged. |
| Programs | Every program opened and closed: its full command line, what started it, how long it ran, and whether it ran as administrator. Windows' own background programs are hidden unless you tick **Background**. |
| Windows settings | Theme, display, sound, mouse, keyboard, region, default apps, privacy, notifications, environment variables, proxy, power plan, time zone, UAC and firewall. Each change shows before → after. |
| Config files | VS Code, Cursor, Git, SSH, npm, PowerShell profiles, Windows Terminal, WSL, the hosts file and Claude Code. Each change shows exactly which lines changed. You can add your own files. |
| Installs & updates | Apps and Store apps installed, updated or removed. Also Windows Updates and new drivers. |
| Startup & background | New startup programs, scheduled tasks and services, plus changes to Winlogon and the debugger hijack keys. This catches software that adds itself. |
| Files & downloads | Files created, changed, renamed or deleted in the folders you choose (Desktop, Documents and Downloads by default). Downloads show the site they came from. |
| Network | Wi-Fi and VPN connections, IP changes, programs that start listening for connections, and the first time each program connects somewhere each day. |
| Devices & power | USB devices, drives, screens and audio devices. Camera, microphone and location use. Lock/unlock, sign-in, sleep/wake, shutdowns, crashes and battery. |
| Screen time | Which app is in front and for how long, with window titles (you can turn titles off). Time away from the PC is counted separately. |
| Security | Windows Security detections and settings, firewall changes and audit-log clearing. As admin it also logs failed sign-ins, new or deleted accounts and lockouts. |
| Resource hogs | Programs using a lot of CPU or memory, low memory, and disks that are almost full. |

It also flags risky things: recursive deletes, running a downloaded script, new startup programs or services, downloaded programs, edits to SSH keys and `.env` files, and more.

Changes made while PC Activity wasn't running are still found when it starts. Examples are a new startup program, an installed app or an edited config file. They're marked **while off**.

### What it never records

Keystrokes, passwords, screenshots, and the contents of messages, emails or web pages. Passwords and tokens in config files and environment variables are replaced with `•••••• (hidden)`. Private browser windows show as "(private window)" in screen time.

## Dashboard

- **Tiles** show counts for the chosen time range. Click one to filter the terminal.
- **Terminal** lists every event, with tabs for Commands + settings, Commands, Settings, Programs, Files, Network, Installs & startup, Devices & power, Screen time, Risky, Security, Problems, Claude Code and Everything. Press `/` to search.
- **Under the terminal:** Copy, Copy as JSON, Save .txt and Save .csv.
- **Click any line** for details: the diff of a config file, before → after for a setting, the site a download came from, window titles for screen time, and the full event.
- **Panels:** screen time per app, programs going online, the settings that change most, the most changed files, and Claude Code's slowest commands and token usage.
- **Alerts:** Windows notifications for risky actions, security warnings, installs, USB devices, settings changes, crashes, and Claude Code needing you.

## Claude Code

Under **Monitoring**, turn on **Log Claude Code sessions** to also log every Claude Code command, prompt, file edit and settings change, in every project. This adds hooks to `%USERPROFILE%\.claude\settings.json` and backs that file up first. Turning it off removes only those hooks.

## Where things are stored

Everything stays on this PC, in `%LOCALAPPDATA%\PCActivity`:

- `activity.jsonl`: the log. It rotates at 64 MB and keeps the last 5 files.
- `config.json`: your choices under Monitoring.
- `state.json`: what it saw last time, used to find changes made while it was off.

The log can still contain private things, like file names, sites programs connect to, and commands with secrets typed into them. Keep it private. **Clear log file…** empties it.

**Start with Windows** adds a `PCActivity` entry to your startup programs. When running as admin, it uses a scheduled task instead, so it starts as admin. If you move the exe, turn it off and on again from the new place.

## Limits

- Programs that start and finish in under a second can be missed.
- Git Bash writes its history when the window closes, so its commands show up then.
- Command Prompt (`cmd.exe`) has no history file. Its commands only show up when they start a program.
- Windows can hide the Wi-Fi name unless location access is on for desktop apps.

## Build

You need Go 1.24 or newer. On Windows, run `build.bat`. From another system:

```
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -H windowsgui" -o PCActivity.exe .
```

The dashboard only listens on `127.0.0.1`. Every request needs a random token that only the app's own window has.
