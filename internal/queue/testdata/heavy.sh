HEAVY_MIN_FREE=20

_heavy_memory_default() {
  memory_pressure -Q | awk '/free percentage/ { gsub("%", "", $NF); print $NF }'
}

_heavy_probe_memory() { eval "${CHECK_PROBE_MEMORY:-_heavy_memory_default}"; }
_heavy_probe_busy() { eval "${CHECK_PROBE_BUSY:-pgrep -fl 'xcodebuild|swift-(build|test)|swift-frontend|rustc|simctl|bazel|(^|/)go (build|test|vet|install|generate|mod download)( |$)|/pkg/tool/[a-z]+_[a-z0-9]+/(compile|link|asm|cgo)( |$)'}"; }
_heavy_probe_cores() { eval "${CHECK_PROBE_CORES:-sysctl -n hw.ncpu}"; }
_heavy_lock() { printf '%s' "${CHECK_HEAVY_LOCK:-$HOME/.cache/check/heavy.lock}"; }

heavy_jobs() {
  local cores jobs
  cores=$(_heavy_probe_cores)
  jobs=$((cores / 2))
  [ "$jobs" -ge 1 ] || jobs=1
  printf '%s\n' "$jobs"
}

_heavy_lock_held() {
  mkdir -p "$(dirname "$(_heavy_lock)")"
  lockf -s -k -t 0 "$(_heavy_lock)" true
  [ "$?" = 75 ]
}

_heavy_started() { echo $(ps -o lstart= -p "$1" 2>/dev/null); }

_heavy_ticket_take() {
  local queue pid
  queue="$(_heavy_lock).queue"
  mkdir -p "$queue"
  pid=$(exec sh -c 'echo $PPID')
  HEAVY_TICKET=$(lockf -k "$queue/next.lock" sh -c '
    n=$(cat "$1/next" 2>/dev/null)
    case "$n" in "" | *[!0-9]*) n=0 ;; esac
    n=$((n + 1))
    echo "$n" >"$1/next"
    ticket=$(printf "%s/%010d.ticket" "$1" "$n")
    echo "$2 $3" >"$ticket.new" && mv "$ticket.new" "$ticket" && echo "$ticket"
  ' sh "$queue" "$pid" "$(_heavy_started "$pid")")
}

_heavy_ahead() {
  local ticket pid started
  for ticket in "$(_heavy_lock).queue"/*.ticket; do
    [ "$ticket" = "$HEAVY_TICKET" ] && return 1
    read -r pid started 2>/dev/null <"$ticket" || continue
    if [ -n "$started" ] && [ "$(_heavy_started "$pid")" = "$started" ]; then
      HEAVY_REASON="process $pid is ahead in the queue"
      return 0
    fi
    rm -f "$ticket"
  done
  return 1
}

_heavy_turn_wait() {
  local said=""
  while _heavy_ahead; do
    [ -n "$said" ] || echo "heavy: waiting: $HEAVY_REASON" >&2
    said=1
    sleep "${CHECK_HEAVY_POLL:-5}"
  done
}

_heavy_reason() {
  local free busy lock
  free=$(_heavy_probe_memory)
  case "$free" in
    '' | *[!0-9]*)
      HEAVY_REASON_KEY=error
      HEAVY_REASON="cannot read free memory (probe printed '$free')"
      return 2
      ;;
  esac
  if [ "$free" -lt "$HEAVY_MIN_FREE" ]; then
    HEAVY_REASON_KEY=memory
    HEAVY_REASON="free memory is $free%, under $HEAVY_MIN_FREE%"
    return 0
  fi
  busy=$(_heavy_probe_busy | head -n 1)
  if [ -n "$busy" ]; then
    HEAVY_REASON_KEY=busy
    HEAVY_REASON="another heavy job is running: $busy"
    return 0
  fi
  lock=$(_heavy_lock)
  if _heavy_lock_held; then
    HEAVY_REASON_KEY=lock
    HEAVY_REASON="the heavy lock is held by process $(cat "$lock" 2>/dev/null)"
    return 0
  fi
  return 1
}

heavy_wait() {
  local seen="" rc
  while :; do
    _heavy_reason
    rc=$?
    [ "$rc" = 1 ] && return 0
    if [ "$rc" = 2 ]; then
      echo "heavy: $HEAVY_REASON" >&2
      return 1
    fi
    if [ "$HEAVY_REASON_KEY" != "$seen" ]; then
      echo "heavy: waiting: $HEAVY_REASON" >&2
      seen="$HEAVY_REASON_KEY"
    fi
    sleep "${CHECK_HEAVY_POLL:-5}"
  done
}

heavy_run() {
  local child="" rc lock marker HEAVY_TICKET=""
  lock=$(_heavy_lock)
  mkdir -p "$(dirname "$lock")"
  marker=$(mktemp "${TMPDIR:-/tmp}/heavy-run.XXXXXX") || return 1
  trap '[ -n "$child" ] && kill "$child" $(cat "$marker" 2>/dev/null) 2>/dev/null; rm -f "$marker" "$HEAVY_TICKET"; exit 130' INT TERM HUP
  _heavy_ticket_take
  while :; do
    _heavy_turn_wait
    heavy_wait || {
      trap - INT TERM HUP
      rm -f "$marker" "$HEAVY_TICKET"
      return 1
    }
    : >"$marker"
    lockf -k -t 0 "$lock" sh -c 'echo $$ >"$1"; echo $$ >"$2"; shift 2; exec "$@"' sh "$lock" "$marker" "$@" <&0 &
    child=$!
    wait "$child"
    rc=$?
    child=""
    [ -s "$marker" ] && break
    if [ "$rc" != 75 ]; then
      break
    fi
  done
  trap - INT TERM HUP
  rm -f "$marker" "$HEAVY_TICKET"
  return "$rc"
}
