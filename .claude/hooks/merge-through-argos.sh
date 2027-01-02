#!/bin/sh
# Claude Code PreToolUse hook: refuses a command that merges a pull request or
# pushes to main directly. Argos merges once its checks pass (see "Merging" in
# the agent instructions). Exit 2 blocks the call and shows Claude the message.
# Reads the hook's JSON on stdin; needs only grep.
input=$(cat)
# Where a command can start inside that JSON: the string's start, a newline
# (written \n), or after ; & | ( and any VAR=value words.
start='(^|"command": ?"|\\n|[;&|(])[[:space:]]*([A-Z_]+=[^[:space:]]*[[:space:]]+)*'
merges="${start}gh pr merge"
merges="$merges|${start}gh api [^;&|]*(pulls/[^/[:space:]]+/merge([^a-z_]|\$)|/auto_merge([^a-z]|\$)|/merges([^a-z]|\$))"
merges="$merges|${start}git (-C [^[:space:]]+ )?push [^;&|]*([[:space:]:]|refs/heads/)main([^a-zA-Z0-9_/.-]|\$)"
merges="$merges|\"tool_name\": ?\"mcp__[^\"]*(merge_pull_request|enable_pr_auto_merge)\""
printf '%s' "$input" | grep -Eq "$merges" || exit 0
# Only for the owner's own words in this conversation, such as "merge it now
# without waiting for Argos".
printf '%s' "$input" | grep -Eq 'ARGOS_DIRECT_MERGE=1 ' && exit 0
cat >&2 <<'MSG'
Blocked: pull requests here are merged by Argos, after the tests, the formal gate and the security review pass. Do not merge or push to main yourself.
Push your branch, open a pull request that is not a draft, then ask for the merge:
  gh api -X POST repos/OWNER/REPO/issues/NUMBER/labels -f 'labels[]=argos-merge'
Argos posts argos/validate, argos/specify-gate and argos/security-review on the commit. If one fails, fix it and push again.
Only if the owner told you in this conversation to skip Argos, start the command with ARGOS_DIRECT_MERGE=1.
MSG
exit 2
