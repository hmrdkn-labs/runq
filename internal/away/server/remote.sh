# shellcheck shell=bash
# Runs on a server over ssh: "send" stores a job from stdin and prints its folder; "run" runs it there
# in a throwaway VM and writes a tar with its output, exit code and files. "ready" tells whether a job
# would get a place now, "free" whether the server may be used at all, and "pack" prints the disk with the packages of the job on stdin. Exit 75
# means: not now, 77: full, 76: it does not work here, 124: over its time limit. Everything is under one
# folder, without sudo. A file "stop" in it turns this off.
set -u
base=$HOME/.cache/runq-away
no() { echo "runq-away: $1" >&2; exit "${2:-75}"; }

# Someone sits at the PC, a game uses the graphics card, or the off switch is there.
taken() {
  [ -e "$base/stop" ] || [ -e /var/lib/runq-away/stop ] && { echo "it is switched off there"; return 0; }
  local session used
  session=$(loginctl show-seat seat0 -p ActiveSession --value 2>/dev/null)
  if [ -n "$session" ] && [ "$(loginctl show-session "$session" -p Class --value 2>/dev/null)" = user ] &&
    [ "$(loginctl show-session "$session" -p IdleHint --value)" = no ]; then
    echo "someone is using it"; return 0
  fi
  if used=$(nvidia-smi --query-gpu=memory.used,utilization.gpu --format=csv,noheader,nounits 2>/dev/null); then
    awk -F, '$1 > 1500 || $2 > 20 { found = 1 } END { exit !found }' <<<"$used" && { echo "its graphics card is in use"; return 0; }
  fi
  pgrep -x 'gamescope|wineserver|wine64|proton' >/dev/null && { echo "a game is running"; return 0; }
  return 1
}

roomy() { [ "$(df --output=avail -BG "$HOME" | tail -n 1 | tr -dc 0-9)" -ge 10 ]; }

clean() {
  # A job holds the lock in its folder. Without one, its script was killed, or it was never started.
  find "$base" -maxdepth 1 -name 'run.*' -mmin +5 | while read -r old; do
    flock -n "$old" true && rm -rf "$old"
  done
  find "$base" -maxdepth 1 -name 'build.*' -mmin +60 -exec rm -rf {} +
  find "$base/bun" "$base/packages" "$base/hub-packages" -mindepth 1 -maxdepth 1 -mtime +7 -exec rm -rf {} + 2>/dev/null
  # Over 6 GB: drop the packages used longest ago first, never the newest.
  while [ "$(du -sm "$base/packages" | cut -f1)" -gt 6000 ] && [ "$(ls "$base/packages" | wc -l)" -gt 1 ]; do
    rm -rf "$base/packages/$(ls -t "$base/packages" | tail -n 1)"
  done
}

# place takes a free place for a project and keeps it until this script ends.
place() { # project, and for whom the last one is kept: "", others, always
  local n room=0 own=0
  slot=
  # Three jobs for four cores, or as many as the file "slots" says. 0: none, and those that run go on.
  slots=$(cat "$base/slots" 2>/dev/null)
  [[ $slots =~ ^[0-9]+$ ]] || slots=$(($(lscpu -p=CORE | grep -v '^#' | sort -u | wc -l) * 3 / 4))
  [ "$slots" -gt 0 ] || no "it takes no jobs for now"
  for ((n = 1; n <= slots; n++)); do exec 9<>"$base/slot$n.lock"; flock -n 9 && { slot=$n; break; }; done
  [ -n "$slot" ] || no "$slots jobs run there already" 77
  # While another project waits ("others"), none takes the last place beside its own jobs. A project
  # with long jobs ("always") never takes it: who comes a minute later would wait for all of one.
  if [ -n "$2" ]; then
    for ((n = 1; n <= slots; n++)); do
      [ "$n" = "$slot" ] && continue
      if flock -n "$base/slot$n.lock" true; then room=1; elif [ "$(cat "$base/slot$n.lock")" = "$1" ]; then own=1; fi
    done
    [ "$2" = always ] && own=1
    [ "$room$own" != 01 ] || no "the last place there is kept for another project" 77
  fi
}

# job makes this script the owner of the folder $dir: whatever ends it, what it started ends too.
job() {
  # First the lock: who does not get it must not clean up what another one runs.
  exec 7<"$dir" && flock -w 5 7 || no "unknown folder"
  unit=runq-away-$(basename "$dir" | tr -dc a-zA-Z0-9)
  watcher=
  trap 'stop; rm -rf "$dir"' EXIT
  trap 'exit 75' INT TERM HUP
  mkdir "$dir/project" "$dir/tmp" "$dir/result"
}
stop() {
  trap '' INT TERM HUP
  [ -n "$watcher" ] && kill "$watcher" 2>/dev/null
  systemctl --user kill -s KILL "$unit.scope" "$unit-packages.scope" 2>/dev/null
}

# follow waits for a process, and gives way at once when someone sits down or the job writes too much.
follow() {
  while kill -0 "$1" 2>/dev/null; do
    if why=$(taken); then stop; no "$why"; fi
    [ "$(du -cm "$dir/result" "$dir/console" 2>/dev/null | tail -n 1 | cut -f1)" -le 500 ] || no "it wrote more than 500 MB" 76
    roomy || { stop; no "it has under 10 GB of disk free"; } # the VM's own disk is a nameless file here
    read -r -t 1 _ <> <(:) || true
  done
  wait "$1" 2>/dev/null
}

# pack sets $packages to the disk with a job's packages, or to nothing when it has none. They are
# installed outside the VM, which has no network. Bun runs none of their scripts.
pack() { # the job's archive, Bun's version
  packages=
  tar -xf "$1" -C "$dir/project" --strip-components=1 src/package.json src/bun.lock 2>/dev/null || return 0
  exec 8>"$base/install.lock"; flock -w 180 8 || no "packages are still being installed"
  local bun=$base/bun/$2 size
  if [ ! -x "$bun/bun" ]; then
    (cd "$dir/tmp" && curl -fsSL -m 90 -o bun.zip "https://github.com/oven-sh/bun/releases/download/bun-v$2/bun-linux-x64.zip" &&
      unzip -q bun.zip && mkdir -p "$bun" && mv bun-linux-x64/bun "$bun/bun") >&2 || no "Bun $2 could not be installed" 76
  fi
  touch "$bun"
  packages=$base/packages/$(cat "$dir/project/package.json" "$dir/project/bun.lock" | sha256sum | cut -c1-16).ext4
  if [ ! -e "$packages" ]; then
    (cd "$dir/project" && HOME=$dir/tmp TMPDIR=$dir/tmp exec systemd-run --user --scope --collect -q --unit "$unit-packages" -p RuntimeMaxSec=300 -p CPUWeight=1 -p IOWeight=1 \
      nice -n 19 "$bun/bun" install --frozen-lockfile --ignore-scripts) </dev/null >"$dir/install.log" 2>&1 8>&- 9>&- &
    follow $! || no "the packages could not be installed: $(tail -n 1 "$dir/install.log")" 76
    # The mark by which the checks repo knows that the packages belong to this lock file.
    sha256sum "$dir/project/bun.lock" | cut -d' ' -f1 >"$dir/project/node_modules/.bun-lock.sha256"
    size=$(($(du -sm --apparent-size "$dir/project/node_modules" | cut -f1) * 3 / 2 + 200))
    PATH=$PATH:/usr/sbin:/sbin mkfs.ext4 -q -m 0 -d "$dir/project/node_modules" "$dir/packages" "${size}M" >&2 && mv "$dir/packages" "$packages" || no "the packages could not be stored" 76
  fi
  touch "$packages"
  flock -u 8
}

mkdir -p "$base/bun" "$base/packages" "$base/hub-packages" "$base/images"

case $1 in
clean) exec 8>"$base/clean.lock"; flock 8; clean ;;
send)
  why=$(taken) && no "$why"
  roomy || no "it has under 10 GB of disk free"
  exec 8>"$base/clean.lock"; flock 8; clean; flock -u 8
  dir=$(mktemp -d "$base/run.XXXXXX") && cat >"$dir/input.tar" && tar -tf "$dir/input.tar" >/dev/null || { rm -rf "${dir:-}"; no "the copy failed"; }
  echo "$dir"
  ;;
free) why=$(taken) && no "$why"; exit 0 ;;
ready)
  why=$(taken) && no "$why"
  exec 8>"$base/clean.lock"; flock 8; clean; flock -u 8
  place "$2" "$3"
  ;;
pack)
  dir=$(mktemp -d "$base/run.XXXXXX") || no "the disk is full"
  job
  pack /dev/stdin "$2"
  echo "$packages"
  ;;
run)
  dir=$2 image=$base/images/$3.qcow2 version=$4 memory=$5 limit=$6 # MB, seconds
  # 7 and 8 are for place. 9 is only there when the gate asks: the name of a disk with packages that is
  # here already, or none. Then nothing outside the VM opens the job's archive.
  case $dir in "$base"/run.*) ;; *) no "unknown folder" ;; esac
  job
  why=$(taken) && no "$why"
  # The other side sends a line every few seconds. Silence means it is gone, also when the connection
  # only looks alive. This must not hold the output open.
  (while read -r -t 20 _; do :; done; kill -TERM $$) <&0 >/dev/null 2>&1 &
  watcher=$!
  [ -e "$image" ] || no "the image $3 is not there"
  place "${7:-}" "${8:-}"
  echo "${7:-}" >"$base/slot$slot.lock"
  [ "$(awk '/^MemAvailable/ { print int($2 / 1024) }' /proc/meminfo)" -ge $((memory + 4000)) ] || no "it has too little memory free"
  # A VM that has just started takes little yet, so what all may take must fit too.
  promised=$(pgrep -u "$(id -u)" -a qemu-system | grep -oE -- ' -m [0-9]+' | awk '{ sum += $2 } END { print sum + 0 }')
  [ $((promised + memory + 4000)) -le "$(awk '/^MemTotal/ { print int($2 / 1024) }' /proc/meminfo)" ] || no "the jobs there may need all its memory" 77

  case ${9:-} in
  "") pack "$dir/input.tar" "$version" ;;
  none) packages= ;;
  *) packages=$base/hub-packages/$9.ext4; touch -c "$packages"; [ -e "$packages" ] || no "its packages are not there" ;;
  esac
  disks=()
  if [ -n "$packages" ]; then
    # shellcheck disable=SC2054 # the commas are QEMU's
    disks=(-drive "file=$packages,format=raw,if=none,id=packages,readonly=on" -device virtio-blk-pci,drive=packages,serial=packages)
  fi

  # The disk is a nameless file over the image, so it is gone when the VM ends, however that happens.
  # There is no network card. The processor is the same everywhere, so that pictures are too.
  ports=()
  for port in out err files exit; do
    ports+=(-chardev "file,id=$port,path=$dir/result/$port" -device "virtserialport,chardev=$port,name=$port")
  done
  started=$SECONDS
  # setpriv: the machine dies with this script, even when that is killed outright.
  TMPDIR=$dir/tmp systemd-run --user --scope --collect -q --unit "$unit" -p RuntimeMaxSec="$limit" -p MemoryMax=$((memory + 1000))M -p MemorySwapMax=0 -p CPUWeight=1 -p IOWeight=1 nice -n 19 setpriv --pdeathsig KILL \
    qemu-system-x86_64 -nodefaults -no-user-config -machine q35,accel=kvm -cpu EPYC-v1 -smp 4 -m "$memory" -display none -vga std -nic none -no-reboot \
    -sandbox on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny -serial "file:$dir/console" \
    -drive "file=$image,format=qcow2,if=none,id=system,snapshot=on" -device virtio-blk-pci,drive=system,bootindex=0 \
    -drive "file=$dir/input.tar,format=raw,if=none,id=input,readonly=on" -device virtio-blk-pci,drive=input,serial=input \
    "${disks[@]}" -device virtio-serial "${ports[@]}" </dev/null >"$dir/qemu.log" 2>&1 8>&- 9>&- &
  follow $!
  code=$(head -c 16 "$dir/result/exit" 2>/dev/null | tr -d '\0')
  if [ -z "$code" ]; then
    [ $((SECONDS - started)) -ge "$limit" ] && no "it passed its time limit of $limit s there" 124
    no "the machine ended before the job: $(tail -n 1 "$dir/qemu.log")" 76
  fi
  [ "$code" = none ] && no "the machine could not start the job" 76
  # The machine is gone, so its place is free, however slowly the result is read.
  exec 9>&-
  timeout -k 5 600 tar -cf - -C "$dir/result" out err files exit || no "its result was not taken"
  ;;
esac
