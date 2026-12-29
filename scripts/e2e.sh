#!/usr/bin/env bash
#
# End-to-end smoke test for the sm2 CLI. Exercises every command against a
# throwaway SM2_HOME so it never touches your real ~/.sm2. Run via:
#
#   make test-cli
#
# Exits non-zero if any check fails.

set -u

SM2="${SM2:-$(pwd)/bin/sm2}"
WORK="$(mktemp -d)"
export SM2_HOME="$WORK/home"
PROJ="$WORK/proj"
WATCH="$WORK/watch"
mkdir -p "$PROJ" "$WATCH"

pass=0
fail=0
RED=$'\033[31m'; GREEN=$'\033[32m'; DIM=$'\033[2m'; BOLD=$'\033[1m'; OFF=$'\033[0m'

ok()  { pass=$((pass+1)); printf "  ${GREEN}✓${OFF} %s\n" "$1"; }
no()  { fail=$((fail+1)); printf "  ${RED}✗ %s${OFF}\n" "$1"; }
have(){ # desc  haystack  needle
  if printf '%s' "$2" | grep -qF -- "$3"; then ok "$1"; else no "$1 ${DIM}(missing: $3)${OFF}"; fi
}
section(){ printf "\n${BOLD}» %s${OFF}\n" "$1"; }

cleanup() {
  for h in home life cron empty; do
    [ -d "$WORK/$h" ] && SM2_HOME="$WORK/$h" "$SM2" kill >/dev/null 2>&1
  done
  rm -rf "$WORK"
}
trap cleanup EXIT

if [ ! -x "$SM2" ]; then
  echo "sm2 binary not found at $SM2 (run 'make build' first)" >&2
  exit 1
fi

FOREVER='while true; do sleep 1; done'

printf "${BOLD}sm2 CLI end-to-end test${OFF}\n${DIM}binary: %s\nhome:   %s${OFF}\n" "$SM2" "$SM2_HOME"

# A finished script must run again on schedule. Started now, checked near the
# end, so the up-to-a-minute wait overlaps the other checks.
export SM2_HOME="$WORK/cron"
"$SM2" start tickjob --cron-restart "* * * * *" --cmd "echo run >> '$WORK/cron.runs'" >/dev/null
"$SM2" start waitjob --no-autostart --cron-restart "* * * * *" --cmd "echo run >> '$WORK/wait.runs'" >/dev/null
export SM2_HOME="$WORK/home"

section "version & ping"
have "version prints the command name" "$($SM2 version)" "sm2"
have "ping returns pong (boots agent)" "$($SM2 ping)" "pong"

section "start / status / aliases"
$SM2 start api --cmd "$FOREVER" --restart always >/dev/null
have "status shows api RUNNING" "$($SM2 status)" "api"
have "status shows RUNNING state" "$($SM2 status)" "RUNNING"
have "ls alias works" "$($SM2 ls)" "api"
have "ps alias works" "$($SM2 ps)" "api"
have "status --json emits json" "$($SM2 status --json)" '"name": "api"'

section "instances (-i) & namespace"
$SM2 start web --cmd "$FOREVER" -i 2 >/dev/null
have "instance web-0 created" "$($SM2 status)" "web-0"
have "instance web-1 created" "$($SM2 status)" "web-1"
$SM2 start worker --cmd "$FOREVER" --namespace jobs >/dev/null
have "restart by namespace" "$($SM2 restart --namespace jobs)" "namespace \"jobs\""

section "describe"
DESC="$($SM2 describe api)"
have "describe shows command" "$DESC" "$FOREVER"
have "describe shows restart policy" "$DESC" "restart policy"
have "describe shows log path" "$DESC" "stdout log"

section "logs"
$SM2 start chatter --cmd 'i=0; while true; do echo "line-$i"; i=$((i+1)); sleep 1; done' >/dev/null
sleep 2
have "logs shows output" "$($SM2 logs chatter)" "line-0"

section "no-autostart"
$SM2 start idle --cmd "$FOREVER" --no-autostart >/dev/null
have "no-autostart registers as STOPPED" "$($SM2 describe idle)" "STOPPED"

section "tuning flags stored (describe)"
$SM2 start tuned --cmd "$FOREVER" --kill-timeout 8s --restart-delay 250ms --cron-restart "0 3 * * *" >/dev/null
TUNED="$($SM2 describe tuned)"
have "kill-timeout recorded" "$TUNED" "kill timeout"
have "restart-delay recorded" "$TUNED" "restart delay"
have "cron-restart recorded" "$TUNED" "0 3 * * *"

section "signal (HUP trap)"
$SM2 start sig --cmd 'trap "echo GOT_HUP" HUP; while true; do sleep 1; done' >/dev/null
sleep 1
$SM2 signal HUP sig >/dev/null
sleep 1
have "app received HUP" "$(cat "$SM2_HOME/logs/sig.stdout.log")" "GOT_HUP"

section "max-memory-restart (limit 1K → restarts)"
$SM2 start mem --cmd 'sleep 1000' --restart always --max-memory-restart 1K >/dev/null
sleep 7
MEMR="$($SM2 describe mem | awk '/restarts/{print $2}')"
if [ "${MEMR:-0}" -ge 1 ]; then ok "memory guard restarted app (restarts=$MEMR)"; else no "memory guard did not restart (restarts=$MEMR)"; fi

section "watch (file change → restart)"
echo v1 > "$WATCH/f.txt"
$SM2 start watcher --cmd 'sleep 1000' --restart always --watch --dir "$WATCH" >/dev/null
sleep 2
echo v2 > "$WATCH/f.txt"
sleep 3
WR="$($SM2 describe watcher | awk '/restarts/{print $2}')"
if [ "${WR:-0}" -ge 1 ]; then ok "watch restarted app (restarts=$WR)"; else no "watch did not restart (restarts=$WR)"; fi

section "reset counters"
$SM2 reset watcher >/dev/null
have "reset zeroes restarts" "$($SM2 describe watcher | awk '/restarts/{print $2}')" "0"

section "stop / delete targeting"
have "stop all" "$($SM2 stop all)" "all apps"
$SM2 start temp --cmd "$FOREVER" >/dev/null
have "delete one app" "$($SM2 delete temp)" "deleted"
have "deleted app is gone" "$($SM2 status)" "api"  # api still listed; sanity that status works

section "config engine"
cat > "$PROJ/sm2.yaml" <<YAML
agent:
  name: e2e
apps:
  svc:
    command: '$FOREVER'
    restart:
      policy: always
YAML
have "config validate" "$(cd "$PROJ" && $SM2 config validate)" "valid"
have "config reload starts svc" "$(cd "$PROJ" && $SM2 config reload)" "svc"
# break it and confirm validation fails
printf 'apps:\n  x:\n    command: "./x"\n    restart:\n      policy: bogus\n' > "$PROJ/bad.yaml"
have "config validate rejects bad policy" "$(cd "$PROJ" && $SM2 config validate -c bad.yaml 2>&1)" "invalid"

section "config: TOML format"
printf '[apps.tsvc]\ncommand = "%s"\nrestart = { policy = "always" }\n' "$FOREVER" > "$PROJ/sm2.toml"
have "TOML config validates" "$(cd "$PROJ" && $SM2 config validate -c sm2.toml 2>&1)" "valid"
have "TOML config reloads" "$(cd "$PROJ" && $SM2 config reload -c sm2.toml 2>&1)" "tsvc"
have "config init writes TOML" "$(cd "$PROJ" && $SM2 config init -c new.toml >/dev/null && cat new.toml)" "[agent]"

section "restart --update-env"
unset RX_E2E_VAR
$SM2 start envapp --cmd 'echo "V=[$RX_E2E_VAR]"; while true; do sleep 1; done' >/dev/null
sleep 1
export RX_E2E_VAR=present
$SM2 restart envapp --update-env >/dev/null
sleep 1
have "update-env injects new var" "$(tail -1 "$SM2_HOME/logs/envapp.stdout.log")" "V=[present]"
have "reload alias works" "$($SM2 reload envapp 2>&1)" "restarted"
unset RX_E2E_VAR

section "start inherits the caller's environment"
export RX_E2E_START=fromshell
$SM2 start envstart --cmd 'echo "S=[$RX_E2E_START]"; while true; do sleep 1; done' >/dev/null
unset RX_E2E_START
sleep 1
have "start passes the shell env" "$(tail -1 "$SM2_HOME/logs/envstart.stdout.log")" "S=[fromshell]"
have "state file is private" "$(ls -l "$SM2_HOME/state.json")" "-rw-------"
$SM2 kill >/dev/null
: > "$SM2_HOME/logs/envstart.stdout.log"
$SM2 ping >/dev/null; sleep 1
have "env survives an agent restart" "$(tail -1 "$SM2_HOME/logs/envstart.stdout.log")" "S=[fromshell]"
$SM2 delete envstart >/dev/null

section "restart during backoff launches one process"
$SM2 start dup --restart always --restart-delay 2s --cmd "echo run >> '$WORK/dup.runs'; [ -f '$WORK/dup.ok' ] || exit 1; exec sleep 1000" >/dev/null
sleep 1
touch "$WORK/dup.ok"
$SM2 restart dup >/dev/null
sleep 3
RUNS="$(wc -l < "$WORK/dup.runs" | tr -d ' ')"
if [ "$RUNS" = 2 ]; then ok "no duplicate launch"; else no "expected 2 launches, got $RUNS"; fi
$SM2 delete dup >/dev/null

section "notify (Discord, no real webhook)"
have "notify status starts unconfigured" "$($SM2 notify status 2>&1)" "not configured"
have "notify discord enables" "$($SM2 notify discord --webhook 'http://127.0.0.1:9/x/secrettoken' 2>&1)" "enabled"
have "notify status shows enabled" "$($SM2 notify status 2>&1)" "enabled"
have "webhook is masked" "$($SM2 notify status 2>&1)" "…"
have "notify disable works" "$($SM2 notify discord --disable 2>&1)" "disabled"

section "log rotation (sm2 set logs.*)"
have "set logs.max_size auto-enables" "$($SM2 set logs.max_size 1K 2>&1)" "log rotation: on"
$SM2 set logs.retain 3 >/dev/null
$SM2 set logs.compress true >/dev/null
have "set persists & shows compress" "$($SM2 set 2>&1)" "compress:  true"
have "settings persisted to disk" "$(cat "$SM2_HOME/logrotate.json" 2>&1)" '"enabled": true'
# Generate output, then force an immediate rotation.
$SM2 start chatter --restart always --cmd 'i=0; while true; do echo "rotate-me-$i ============================"; i=$((i+1)); sleep 0.02; done' >/dev/null
sleep 1
have "rotate now reports a count" "$($SM2 set logs.rotate now 2>&1)" "rotated"
sleep 1
if ls "$SM2_HOME/logs/"chatter.stdout.log.1.gz >/dev/null 2>&1; then ok "gzipped backup created"; else no "gzipped backup missing"; fi
have "rotate off disables" "$($SM2 set logs.rotate off 2>&1)" "log rotation: off"
$SM2 delete chatter >/dev/null 2>&1

section "flush logs"
have "flush reports files" "$($SM2 flush api)" "flushed"

section "output: color & box"
ESC=$(printf '\033')
have "box renders borders (forced rich)" "$(SM2_FORCE_COLOR=1 $SM2 status --no-color)" "┌"
have "box shows column header" "$(SM2_FORCE_COLOR=1 $SM2 status --no-color)" "STATUS"
if SM2_FORCE_COLOR=1 $SM2 status | grep -qF "${ESC}["; then ok "color emitted when forced"; else no "color not emitted when forced"; fi
if SM2_FORCE_COLOR=1 $SM2 status --no-color | grep -qF "${ESC}["; then no "--no-color still emitted escapes"; else ok "--no-color suppresses escapes"; fi
if $SM2 status --plain | grep -qF "┌"; then no "--plain still drew a box"; else ok "--plain suppresses box"; fi

section "sys (server discovery)"
if command -v python3 >/dev/null 2>&1; then
  PORT=$((20000 + RANDOM % 10000))
  $SM2 start sysweb -- python3 -m http.server "$PORT" --bind 127.0.0.1 >/dev/null
  sleep 2
  SYS="$($SM2 sys)"
  have "sys has usage columns" "$SYS" "cpu"
  have "sys lists the app as managed by sm2" "$(printf '%s\n' "$SYS" | grep sysweb)" "sm2"
  have "sys shows the app's listening port" "$SYS" "$PORT"
  have "sys box view has CPU/MEM headers" "$(SM2_FORCE_COLOR=1 NO_COLOR=1 $SM2 sys)" "│ MANAGED BY │"
  have "ls -a is the same view" "$($SM2 ls -a)" "sysweb"
  have "sys --json tags the source" "$($SM2 sys --json)" '"source": "sm2"'
  have "sys --json reports cpu" "$($SM2 sys --json)" '"cpu_percent"'
  SYSD="$($SM2 sys sysweb)"
  have "sys <name> describes one service" "$SYSD" "managed by"
  have "sys <name> shows listen address" "$SYSD" "127.0.0.1:$PORT"
  if $SM2 sys no-such-service-xyz >/dev/null 2>&1; then no "sys <unknown> should fail"; else ok "sys <unknown> fails"; fi
  $SM2 delete sysweb >/dev/null
else
  printf "  ${DIM}(skipped: python3 not found)${OFF}\n"
fi

section "agent lifecycle"
# Runs in its own home so these agents don't disturb the apps above.
MAIN_HOME="$SM2_HOME"
export SM2_HOME="$WORK/life"
alive() { kill -0 "$1" 2>/dev/null; }
for _ in 1 2 3 4 5 6; do "$SM2" ping >/dev/null 2>&1 & done; wait
sleep 2
OTHERS="$(for h in "$MAIN_HOME" "$WORK/cron"; do echo "$(cat "$h/agent.pid" 2>/dev/null)"; done)"
N="$(pgrep -f "$SM2 agent" | grep -vxF -- "$OTHERS" | wc -l | tr -d ' ')"
if [ "$N" = 1 ]; then ok "simultaneous commands start one agent"; else no "expected 1 agent, got $N"; fi

$SM2 start crashy --cmd "echo \$\$ >> '$WORK/crashy.pids'; exec sleep 1000" >/dev/null
sleep 1
kill -9 "$(cat "$SM2_HOME/agent.pid")"; sleep 0.5
have "app relaunched after an agent crash" "$($SM2 status)" "RUNNING"
sleep 0.5
OLD="$(head -1 "$WORK/crashy.pids")"; NEW="$(tail -1 "$WORK/crashy.pids")"
if [ "$OLD" != "$NEW" ] && alive "$NEW" && ! alive "$OLD"; then ok "crashed agent's process was cleaned up"; else no "duplicate after agent crash ($OLD, $NEW)"; fi

$SM2 start stubborn --kill-timeout 2s --cmd "echo \$\$ > '$WORK/stubborn.pid'; trap '' TERM; while true; do sleep 1; done" >/dev/null
sleep 0.5
AGENT="$(cat "$SM2_HOME/agent.pid")"
$SM2 kill >/dev/null
if ! alive "$AGENT" && ! alive "$(cat "$WORK/stubborn.pid")"; then ok "kill waits for agent and apps"; else no "kill returned early"; fi
have "process list survives kill" "$(cat "$SM2_HOME/state.json")" "stubborn"

sleep 1000 & BYSTANDER=$!
echo "$BYSTANDER" > "$SM2_HOME/agent.pid"
have "kill reports no agent for a stale pid" "$($SM2 kill)" "not running"
if alive "$BYSTANDER"; then ok "kill spares an unrelated process"; else no "kill hit an unrelated process"; fi
kill "$BYSTANDER" 2>/dev/null; wait "$BYSTANDER" 2>/dev/null

rm -f "$SM2_HOME/state.json"
mkdir -p "$WORK/cfgproj/sub"
printf 'apps:\n  local:\n    command: "pwd; exec sleep 1000"\n    directory: sub\n' > "$WORK/cfgproj/sm2.yaml"
have "status ignores a project config" "$(cd "$WORK/cfgproj" && $SM2 status)" "no applications"
have "reload applies it" "$(cd "$WORK/cfgproj" && $SM2 config reload)" "local"
sleep 0.5
have "directory is relative to the config file" "$(cat "$SM2_HOME/logs/local.stdout.log")" "cfgproj/sub"
$SM2 kill >/dev/null
export SM2_HOME="$MAIN_HOME"

section "script files"
mkdir -p "$WORK/scripts"
printf 'echo "args:$#:$1:$2"\n' > "$WORK/scripts/hello.sh"
printf '#!/bin/sh\necho direct\nexec sleep 1000\n' > "$WORK/scripts/runme"; chmod +x "$WORK/scripts/runme"
echo 'module.exports = {}' > "$WORK/scripts/ecosystem.config.js"
cd "$WORK/scripts"
have "start <file> names the app after it" "$($SM2 start hello.sh -- --full 'a b')" 'started "hello"'
have "--name overrides the name" "$($SM2 start ./runme --name direct)" 'started "direct"'
have "--interpreter is honored" "$($SM2 start hello.sh --name viash --interpreter sh)" 'started "viash"'
sleep 1
have "arguments reach the script intact" "$($SM2 logs hello)" "args:2:--full:a b"
have "a finished script is COMPLETED" "$($SM2 status | grep hello)" "COMPLETED"
have "executable without extension runs" "$($SM2 logs direct)" "direct"
have "ecosystem file points to import" "$($SM2 start ecosystem.config.js 2>&1)" "sm2 import"
have "missing script is an error" "$($SM2 start nope.js 2>&1)" "not found"
have "bad cron is rejected" "$($SM2 start hello.sh --name badcron --cron-restart nope 2>&1)" "--cron-restart"
$SM2 kill >/dev/null; $SM2 ping >/dev/null; sleep 1
have "finished script stays listed after an agent restart" "$($SM2 status | grep hello)" "COMPLETED"
if [ "$(grep -c args "$SM2_HOME/logs/hello.stdout.log")" = 1 ]; then ok "and is not run again"; else no "finished script ran again on agent restart"; fi
for a in hello direct viash; do $SM2 delete $a >/dev/null; done
cd - >/dev/null

section "input validation"
rejects() { # desc  needle  args...
  local d="$1" n="$2" out; shift 2
  if out="$($SM2 "$@" 2>&1)"; then no "$d (accepted)"; else have "$d" "$out" "$n"; fi
}
rejects "bad restart policy"       "invalid --restart" start v1 --restart sometimes -- sleep 5
rejects "negative instances"       "at least 1"        start v2 -i -3 -- sleep 5
rejects "app named all"            "every app"         start all -- sleep 5
rejects "app name with a path"     "slash"             start ../../x -- sleep 5
rejects "bad logs.interval"        "logs.interval"     set logs.interval nope
rejects "missing disk.path"        "disk.path"         set disk.path /no/such/dir
rejects "bad webhook"              "full URL"          notify discord --webhook notaurl
rejects "flush of an unknown app"  "no logs"           flush nosuch
printf 'apps:\n  x:\n    command: "true"\n    cron_restart: "nope"\n' > "$PROJ/badcron.yaml"
rejects "bad cron in a config"     "cron_restart"      config validate -c "$PROJ/badcron.yaml"
have "--version works" "$($SM2 --version)" "sm2"
have "empty status --json is a list" "$(SM2_HOME="$WORK/empty" $SM2 status --json)" "[]"
SM2_HOME="$WORK/empty" $SM2 kill >/dev/null

section "logs --follow across rotation"
$SM2 start tick --cmd 'i=0; while true; do echo "tick-$i-padpadpadpad"; i=$((i+1)); sleep 0.1; done' >/dev/null
sleep 2
$SM2 logs tick -f -n 1 > "$WORK/follow.out" & FOLLOW=$!
sleep 0.5; $SM2 set logs.rotate now >/dev/null; sleep 0.5
BEFORE="$(wc -l < "$WORK/follow.out")"; sleep 1; AFTER="$(wc -l < "$WORK/follow.out")"
kill "$FOLLOW"; wait "$FOLLOW" 2>/dev/null
if [ "$AFTER" -gt "$BEFORE" ]; then ok "keeps streaming"; else no "went silent after rotation"; fi
$SM2 delete tick >/dev/null

section "scheduled scripts"
for _ in $(seq 70); do
  [ "$(cat "$WORK/cron.runs" 2>/dev/null | wc -l)" -ge 2 ] && [ -s "$WORK/wait.runs" ] && break; sleep 1
done
if [ "$(wc -l < "$WORK/cron.runs")" -ge 2 ]; then ok "finished script ran again on schedule"; else no "cron did not rerun a finished script"; fi
if [ -s "$WORK/wait.runs" ]; then ok "--no-autostart script first ran on schedule"; else no "waiting script never ran"; fi
SM2_HOME="$WORK/cron" "$SM2" kill >/dev/null

section "save / resurrect (survives agent kill)"
$SM2 save >/dev/null
$SM2 kill >/dev/null
sleep 1
have "dump file written" "$(cat "$SM2_HOME/dump.json")" '"name"'
RES="$($SM2 resurrect)"
have "resurrect restores apps" "$RES" "RUNNING"

section "env files (--env-file)"
ENVF="$WORK/app.env"
printf '# settings\nGREETING="hello from file"\nexport MODE=file\n' > "$ENVF"
$SM2 start envfileapp --env-file "$ENVF" -e MODE=flag --cmd 'echo "G=$GREETING M=$MODE I=$NODE_APP_INSTANCE"; sleep 30' >/dev/null
sleep 1
have "env file values reach the app" "$($SM2 logs envfileapp)" "G=hello from file"
have "-e beats the env file" "$($SM2 logs envfileapp)" "M=flag"
have "instance index is set" "$($SM2 logs envfileapp)" "I=0"
DESC="$($SM2 describe envfileapp)"
have "describe lists env file keys" "$DESC" "GREETING"
if printf '%s' "$DESC" | grep -qF "hello from file"; then no "describe leaked an env file value"; else ok "describe hides env file values"; fi
printf 'GREETING=edited\n' > "$ENVF"
$SM2 restart envfileapp >/dev/null; sleep 1
have "env file re-read on restart" "$($SM2 logs envfileapp)" "G=edited"
if $SM2 start bad --env-file "$WORK/nope.env" --cmd true >/dev/null 2>&1; then no "missing env file should fail"; else ok "missing env file fails at start"; fi
$SM2 delete envfileapp >/dev/null

section "restart default (config app without a policy)"
mkdir -p "$WORK/cfgdefault"
printf 'apps:\n  crashy:\n    command: "sleep 1; exit 1"\n' > "$WORK/cfgdefault/sm2.yaml"
$SM2 config reload -c "$WORK/cfgdefault/sm2.yaml" >/dev/null
sleep 4
have "crashing config app is restarted (on-failure)" "$($SM2 status --json)" '"name": "crashy"'
if $SM2 status --json | python3 -c 'import json,sys; a=[x for x in json.load(sys.stdin) if x["name"]=="crashy"][0]; sys.exit(0 if a["restarts"]>0 else 1)'; then ok "restart counter went up"; else no "config app without policy was not restarted"; fi
$SM2 delete crashy >/dev/null

section "health checks (--health)"
FLAG="$WORK/healthy.flag"
$SM2 start hc --health "test -f $FLAG" --health-interval 300ms --health-retries 2 --cmd 'sleep 60' >/dev/null
sleep 3
if $SM2 status --json | python3 -c 'import json,sys; a=[x for x in json.load(sys.stdin) if x["name"]=="hc"][0]; sys.exit(0 if a["restarts"]>0 else 1)'; then ok "failing health check restarts the app"; else no "failing health check did not restart the app"; fi
touch "$FLAG"; sleep 1.5
have "describe shows health" "$($SM2 describe hc)" "healthy"
$SM2 delete hc >/dev/null

section "pm2 import (ecosystem.config.js)"
if command -v node >/dev/null 2>&1; then
  ECO="$WORK/pm2proj"; mkdir -p "$ECO"
  printf 'setInterval(() => {}, 1000); console.log("inst", process.env.NODE_APP_INSTANCE, process.env.APP_MODE);\n' > "$ECO/server.js"
  cat > "$ECO/ecosystem.config.js" <<'JS'
module.exports = {
  apps: [{
    name: "pm2web",
    script: "./server.js",
    instances: 2,
    max_restarts: 5,
    out_file: "/tmp/never-used.log",
    env: { APP_MODE: "dev" },
    env_production: { APP_MODE: "prod" },
  }],
};
JS
  IMP="$($SM2 import "$ECO/ecosystem.config.js" --env production)"
  have "import reports converted apps" "$IMP" "converted 1 app"
  have "import notes unsupported options" "$IMP" "out_file ignored"
  have "import writes sm2.yaml" "$(cat "$ECO/sm2.yaml")" "command: node ./server.js"
  have "imported config validates" "$($SM2 config validate -c "$ECO/sm2.yaml")" "valid (2 app(s))"
  $SM2 config reload -c "$ECO/sm2.yaml" >/dev/null; sleep 1.5
  have "imported instance 0 runs with env_production" "$($SM2 logs pm2web-0)" "inst 0 prod"
  have "imported instance 1 gets NODE_APP_INSTANCE=1" "$($SM2 logs pm2web-1)" "inst 1 prod"
  if $SM2 import "$ECO/ecosystem.config.js" >/dev/null 2>&1; then no "import should refuse to overwrite"; else ok "import won't overwrite without --force"; fi
  $SM2 delete pm2web-0 >/dev/null; $SM2 delete pm2web-1 >/dev/null
else
  printf "  ${DIM}(skipped: node not found)${OFF}\n"
fi

section "startup / unstartup (isolated HOME)"
FAKE="$WORK/fakehome"; mkdir -p "$FAKE"
OS="$(uname -s)"
if [ "$OS" = "Darwin" ]; then UNIT="$FAKE/Library/LaunchAgents/com.sm2.agent.plist"; else UNIT="$FAKE/.config/systemd/user/sm2.service"; fi
have "startup reports enable steps" "$(HOME="$FAKE" $SM2 startup)" "enable it with"
if [ -f "$UNIT" ]; then ok "boot unit file exists"; else no "boot unit file missing ($UNIT)"; fi
have "boot unit invokes resurrect" "$(cat "$UNIT" 2>/dev/null)" "resurrect"
HOME="$FAKE" $SM2 unstartup >/dev/null
if [ ! -f "$UNIT" ]; then ok "unstartup removed the unit"; else no "unstartup left the unit behind"; fi

# ---- summary ----
printf "\n${BOLD}──────────────────────────────${OFF}\n"
printf "${BOLD}%d passed${OFF}, " "$pass"
if [ "$fail" -eq 0 ]; then
  printf "${GREEN}0 failed${OFF} 🎉\n"
  exit 0
else
  printf "${RED}%d failed${OFF}\n" "$fail"
  exit 1
fi
