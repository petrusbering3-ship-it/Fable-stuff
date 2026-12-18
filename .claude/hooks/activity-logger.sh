#!/usr/bin/env bash
# Claude Code activity logger.
#
# Wired to (nearly) every hook event in .claude/settings.json. Each event's
# JSON payload arrives on stdin and is appended to:
#
#   .claude/logs/activity.jsonl  - one full JSON record per event (always)
#   .claude/logs/activity.log    - one readable line per event (needs jq)
#
# Set CLAUDE_ACTIVITY_LOG_DIR to write somewhere else.
# This script never blocks Claude: it prints nothing and always exits 0.

LOG_DIR="${CLAUDE_ACTIVITY_LOG_DIR:-${CLAUDE_PROJECT_DIR:-.}/.claude/logs}"
mkdir -p "$LOG_DIR" 2>/dev/null || exit 0

# Read the payload and flatten it to one line. JSON escapes newlines inside
# strings as \n, so removing raw newline characters keeps it valid JSON.
payload="$(cat | tr -d '\r\n')"
[ -z "$payload" ] && payload='{}'

ts="$(date '+%Y-%m-%dT%H:%M:%S%z' 2>/dev/null)"

printf '{"ts":"%s","data":%s}\n' "$ts" "$payload" >> "$LOG_DIR/activity.jsonl" 2>/dev/null

if command -v jq >/dev/null 2>&1; then
  line="$(printf '%s' "$payload" | jq -r --arg ts "$ts" '
    def cut(n): if length > n then .[0:n] + "..." else . end;
    def oneline: gsub("[\\r\\n\\t]+"; " ");
    def rest: del(.session_id, .transcript_path, .cwd, .hook_event_name, .permission_mode) | tojson;
    def target:
      .tool_input as $i
      | if ($i | type) != "object" then ($i | tojson)
        else ($i.command // $i.file_path // $i.notebook_path // $i.path
              // $i.pattern // $i.url // $i.query // $i.skill // $i.description
              // ($i | tojson))
        end
      | tostring;
    (.hook_event_name // "?") as $ev
    | ($ev | . + "                    " | .[0:20]) as $evpad
    | (if   $ev == "PreToolUse"         then "\(.tool_name) -> \(target)"
       elif $ev == "PostToolUse"        then "\(.tool_name) ok -> \(target)"
       elif $ev == "PostToolUseFailure" then "\(.tool_name) FAILED -> \(target) :: \(.error // "" | tostring)"
       elif $ev == "PermissionRequest"  then "\(.tool_name) asks permission -> \(target)"
       elif $ev == "PermissionDenied"   then "\(.tool_name) DENIED -> \(target)"
       elif $ev == "UserPromptSubmit"   then "prompt: \(.prompt // "")"
       elif $ev == "SessionStart"       then "source=\(.source // "?") model=\(.model // "?")"
       elif $ev == "SessionEnd"         then "reason=\(.reason // "?")"
       elif $ev == "Notification"       then "\(.message // rest)"
       elif $ev == "MessageDisplay"     then "claude: \(.delta // .message // rest)"
       else rest
       end) as $msg
    | "\($ts)  \($evpad) \($msg | tostring | oneline | cut(600))"
  ' 2>/dev/null)"
  [ -n "$line" ] && printf '%s\n' "$line" >> "$LOG_DIR/activity.log" 2>/dev/null
fi

exit 0
