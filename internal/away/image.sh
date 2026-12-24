# shellcheck shell=bash
# Builds the one Linux image that jobs run in, on a server, from public packages only. Prints its path.
# The same file must be used on every server: two builds may hold different package versions, and so
# draw pictures differently. Every download is pinned and checked.
set -eu
base=$HOME/.cache/runq-away
images=$base/images
debian=20261217-2695
chrome=159.0.8154.112-1
chrome_sum=41145cd1d7b45a1e6138cb5dd57af3ceadd500693c011638c9befc8be8cede84
bun=1.4.4
bun_sum=bf8ccbfb2b0b80159e0f9a6d15c55317add8077534dbc6130a3edb52fccb395c
node=24.21.0
node_sum=fd8e59d5a511510f6a298afb548f18c7d2b1be404d8b4a27d94fbe49f56cb2d6

mkdir -p "$images"
work=$(mktemp -d "$base/build.XXXXXX")
trap 'rm -rf "$work"' EXIT
cd "$work"

cloud=https://cloud.debian.org/images/cloud/trixie/$debian
file=debian-13-genericcloud-amd64-$debian.qcow2
curl -fsSL -o base.qcow2 "$cloud/$file"
echo "$(curl -fsSL "$cloud/SHA512SUMS" | awk -v f="$file" '$2 == f { print $1 }')  base.qcow2" | sha512sum -c --quiet

# Runs in the VM as root, once for every job. Its disks and channels are the only way in and out.
cat >job.sh <<'JOB'
#!/bin/bash
ports=/dev/virtio-ports
end() { echo "$1" >"$ports/exit"; sync; systemctl poweroff --force --force; }
trap 'end none' EXIT # until the command has run
mkdir -p /work && cd /work && tar -xf /dev/disk/by-id/virtio-input || exit
if [ -e /dev/disk/by-id/virtio-packages ]; then
  # Read-only below, writable above: a tool may keep a cache there.
  mkdir -p src/node_modules packages above work && mount -t ext4 -o ro /dev/disk/by-id/virtio-packages packages || exit
fi
chown -R job:job src above
if [ -d packages ]; then
  mount -t overlay overlay -o lowerdir=packages,upperdir=above,workdir=work src/node_modules || exit
fi
mapfile -d '' argv <job/argv
cd src || exit
touch /run/started
runuser -u job -- env -i HOME=/home/job USER=job PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 TZ=UTC NO_COLOR=1 CHECK_ROOT=/work/src \
  "${argv[@]}" </dev/null >"$ports/out" 2>"$ports/err"
code=$?
# Only plain files that the job wrote in the folders it named, read as the job's own user.
mapfile -d '' folders <../job/collect
if [ ${#folders[@]} -gt 0 ]; then
  runuser -u job -- find "${folders[@]}" -type f -newer /run/started -print0 2>/dev/null |
    runuser -u job -- tar --null -T - -cf - >"$ports/files" 2>/dev/null
fi
trap - EXIT
end "$code"
JOB

cat >job.service <<'UNIT'
[Unit]
Description=The one job of this machine
After=local-fs.target
[Service]
Type=oneshot
ExecStart=/usr/local/sbin/job.sh
StandardOutput=journal+console
StandardError=journal+console
[Install]
WantedBy=multi-user.target
UNIT

cat >install.sh <<INSTALL
#!/bin/bash
set -eux
export DEBIAN_FRONTEND=noninteractive
cd /root
curl -fsSL -o chrome.deb https://dl.google.com/linux/chrome/deb/pool/main/g/google-chrome-stable/google-chrome-stable_${chrome}_amd64.deb
echo "$chrome_sum  chrome.deb" | sha256sum -c
curl -fsSL -o bun.zip https://github.com/oven-sh/bun/releases/download/bun-v$bun/bun-linux-x64.zip
echo "$bun_sum  bun.zip" | sha256sum -c
curl -fsSL -o node.tar.xz https://nodejs.org/dist/v$node/node-v$node-linux-x64.tar.xz
echo "$node_sum  node.tar.xz" | sha256sum -c
apt-get update
apt-get install -y --no-install-recommends unzip xz-utils jq git perl python3 strace \
  fonts-liberation fonts-noto-core fonts-noto-cjk fonts-noto-color-emoji ./chrome.deb
unzip -q bun.zip && install -m 755 bun-linux-x64/bun /usr/local/bin/bun && ln -s bun /usr/local/bin/bunx
# Cloudflare's local runtime is started by Node, not Bun.
tar -xJf node.tar.xz --strip-components=1 -C /usr/local node-v$node-linux-x64/bin node-v$node-linux-x64/lib
useradd -m -s /bin/bash job
ln -sf /usr/share/zoneinfo/UTC /etc/localtime && echo Etc/UTC >/etc/timezone
systemctl enable job.service
systemctl disable google-chrome.timer apt-daily.timer apt-daily-upgrade.timer unattended-upgrades.service ssh.service ssh.socket || true
systemctl mask systemd-networkd-wait-online.service e2scrub_reap.service man-db.timer
rm -rf chrome.deb node.tar.xz bun.zip bun-linux-x64 /etc/apt/sources.list.d/google-chrome*
apt-get purge -y cloud-init && apt-get autoremove -y && apt-get clean
rm -rf /var/lib/cloud /etc/netplan/* /var/lib/apt/lists/* /root/install.sh
dpkg-query -W >/usr/local/share/packages.txt
sed -i 's/^GRUB_TIMEOUT=.*/GRUB_TIMEOUT=0/' /etc/default/grub && update-grub
fstrim -av
INSTALL

indent() { sed 's/^/      /' "$1"; }
cat >user-data <<DATA
#cloud-config
ssh_pwauth: false
disable_root: true
write_files:
  - path: /usr/local/sbin/job.sh
    permissions: '0755'
    content: |
$(indent job.sh)
  - path: /etc/systemd/system/job.service
    content: |
$(indent job.service)
  - path: /root/install.sh
    permissions: '0755'
    content: |
$(indent install.sh)
runcmd:
  # Not straight to the serial line: its login prompt hangs up whoever writes there.
  - [sh, -c, '/root/install.sh >/run/install.log 2>&1 && echo IMAGE-READY >>/run/install.log; cat /run/install.log >/dev/ttyS0; systemctl --no-block poweroff']
DATA
echo "instance-id: image" >meta-data
cloud-localds seed.iso user-data meta-data

# The boot loader needs a display adapter, though nothing is shown.
qemu-img create -q -f qcow2 -F qcow2 -b base.qcow2 disk.qcow2 12G
timeout 1200 qemu-system-x86_64 -nodefaults -no-user-config -machine q35,accel=kvm -cpu EPYC-v1 -smp 4 -m 3G -display none -vga std \
  -drive file=disk.qcow2,if=virtio,discard=unmap -drive file=seed.iso,if=virtio,format=raw,readonly=on \
  -nic user,model=virtio -serial file:console.log -no-reboot
grep -q '^IMAGE-READY' console.log || { cp console.log "$base/image-failed.log"; echo "the image was not built: see $base/image-failed.log" >&2; exit 1; }
qemu-img convert -O qcow2 -c -o compression_type=zstd disk.qcow2 image.qcow2
name=$(sha256sum image.qcow2 | cut -c1-16)
mv image.qcow2 "$images/$name.qcow2"
echo "$images/$name.qcow2"
