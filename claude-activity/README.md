# Claude Activity

A small Windows app that logs everything Claude Code does and shows it in a live dashboard.

## Use it

1. Run `ClaudeActivity.exe`. A dashboard window opens.
2. Click **Global logging off** in the top bar to switch it on. From then on every Claude Code session on this computer is logged, in every project.
3. Start or restart a Claude Code session. Its activity appears in the dashboard as it happens.

Close the window to quit. Run the exe again whenever you want to look; logging keeps working while the dashboard is closed.

To stop logging, click **Global logging on** to switch it off. This removes only the hooks this app added.

## What it shows

- **Tiles:** total events, commands run and failed, settings changes, prompts, file edits, tool calls, errors and denials, risky actions, tokens used, sessions. Click a tile to filter the terminal.
- **Terminal:** every command and settings change, with how long each command took and whether it worked. Tabs for Commands, Settings, Prompts, Files, Risky, Git, Web, Agents & MCP, all tools, errors and everything. Search with `/`.
- **Under the terminal:** Copy, Copy as JSON, Save .txt, Save .csv, Pause, and display options.
- **Details:** click any line to see the full event. For edits, it shows what changed, plus command output and errors.
- **Risky actions:** recursive deletes, `sudo`, piping a download into a shell, force pushes, `git reset --hard`, registry and execution-policy changes, publishing packages, and anything that touches `.env`, SSH keys or other credential files.
- **Charts:** tool calls over time, top tools, top commands, slowest commands, most edited files, and token usage per session (read from Claude Code's own session files).
- **Alerts:** Windows notifications when Claude needs your permission, a command fails, something risky happens, settings change, or Claude finishes a reply. Choose which under **Alerts**.

## Where things are stored

- Log: `%USERPROFILE%\.claude\activity-logs\activity.jsonl`. It rotates at 100 MB.
- Hooks: added to `%USERPROFILE%\.claude\settings.json`. Before the first change, a backup is saved next to it as `settings.json.before-claude-activity.bak`.

The log can contain anything Claude Code saw, including secrets in commands or files. Keep it private. **Clear log file…** empties it.

The hooks point at the exe where it was when you switched logging on. If you move the exe, switch logging off and on again from the new place.

## Build

You need Go 1.24 or newer. On Windows, run `build.bat`. From another system:

```
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -H windowsgui" -o ClaudeActivity.exe .
```

The dashboard only listens on `127.0.0.1`. Every request needs a random token that only the app's own window has.
