#!/bin/bash
# Boots disk.raw in QEMU with an empty disk 1, next to a fake metadata service, S3 and registry.
# Cases 7 and 8 install the published Rocky 9, Ubuntu and Rocky 10 boot images one after the other
# on the same disks, 7 by kexec and 8 by reboot. The instance pulls them from Docker Hub itself.
#   usage: test/boot.sh          all cases, JOBS at a time (default 2, each takes 2 GB of RAM)
#          test/boot.sh <case>   one case, with the fakes already running
# Each case is one instance: i-1 talks to port 9001, i-2 to port 9002, and so on.
set -euo pipefail
s3=/tmp/s3

if [ $# = 0 ]; then
  image() { printf 'IMAGE=10.0.2.2:9001/%s\n' "$1"; }  # 10.0.2.2 is the host, as seen by the guest
  mkdir -p $s3/definitions/{default,web} $s3/instances/i-{1,2,4,5,6,7,8}
  image wrong > $s3/definitions/default/definition.env
  image target > $s3/definitions/web/definition.env
  { image target; echo TRANSITION=reboot; } > $s3/instances/i-2/definition.env
  image empty > $s3/instances/i-5/definition.env
  touch $s3/instances/i-{1,2,4,5,6}/install
  printf '#!/bin/sh\necho "RC.LOCAL FROM S3 RAN AS $(id -un)"\n' > $s3/instances/i-4/rc.local

  fake $s3 /target.tar > /tmp/fake.out 2> /tmp/fake.log &
  until grep -q ready /tmp/fake.out; do
    kill -0 $! || { cat /tmp/fake.log; exit 1; }
    sleep 0.2
  done
  printf '%s\n' 1-kexec 2-reboot 3-nothing 4-rc-local 5-not-bootable 6-which-disk 7-convert-by-kexec 8-convert-by-reboot |
    xargs -P "${JOBS:-2}" -n 1 "$0"
  exit
fi

n=${1%%-*}
dir=$(mktemp -d)
log=$dir/serial.log
part="$dir/disk0?offset=1048576"
qemu=

fail() {
  [ -s "$log" ] || echo "the machine printed nothing on the serial console"
  cat "$log"
  echo "FAIL: $*" >&2
  exit 1
}
trap '[ -z "$qemu" ] || kill "$qemu" 2>/dev/null || true' EXIT

# bootindex: without it the BIOS boots the disk that answers first, and that is sometimes disk 1.
boot() {  # boot [qemu option]...: start the instance. It keeps its two disks from boot to boot.
  : > "$log"
  qemu-system-x86_64 -enable-kvm -cpu host -m 2048 -display none -serial "file:$log" \
    -drive "file=$dir/disk0,if=none,id=d0,format=raw" -device nvme,drive=d0,serial=disk0,bootindex=1 \
    -drive "file=$dir/disk1,if=none,id=d1,format=raw" -device nvme,drive=d1,serial=disk1 \
    -netdev user,id=n0 -device virtio-net-pci,netdev=n0 "$@" &
  qemu=$!
}

in_order() {  # in_order <pattern>...: the log has every pattern, each one after the one before it
  local p at=0 line
  for p in "$@"; do
    line=$(grep -an -m 1 -- "$p" < <(tail -n "+$((at + 1))" "$log")) || { missing=$p; return 1; }
    at=$((at + ${line%%:*}))
  done
}

# The memory OS is an Ubuntu too, so a pattern only counts after the patterns before it.
expect() {  # expect <pattern>...: wait until the patterns are in the log in this order, then turn the instance off
  for _ in $(seq 600); do
    in_order "$@" && break
    grep -q 'Kernel panic' "$log" && break
    [[ "$*" != *FAILED* ]] && grep -q 'FAILED, staying in the memory OS' "$log" && break
    kill -0 "$qemu" 2>/dev/null || break
    sleep 1
  done
  kill "$qemu" 2>/dev/null || true
  wait "$qemu" 2>/dev/null || true
  qemu=
  in_order "$@" || fail "$n: the log has no '$missing' after the patterns before it"
}

seen() {  # seen: the kernel version, command line and OS name of the system that booted last
  local p
  for p in 'Linux version [^ ]*' 'Command line: .*' 'Welcome to .*'; do
    sed 's/\x1b\[[0-9;]*m//g; s/\r//' "$log" | grep -ao -- "$p" | tail -n 1
  done
}

refuse() { ! grep -q -- "$1" "$log" || fail "$n: the log has '$1'"; }
memory_os_true() {
  local files
  files=$(debugfs -R 'ls -p /' "$part" 2>/dev/null)
  grep -q '/target-vmlinuz/' <<< "$files" || fail "$n: disk 0 has no target-vmlinuz"
  grep -q '/memory-os.true/' <<< "$files"
}

# published <tag> <transition> <OS name> [qemu option]...: install docker.io/config0/ec2-boot-image-<tag>
# on the disks of this case, which may already hold another OS, and boot it.
published() {
  local image=docker.io/config0/ec2-boot-image-$1 transition=$2 os=$3
  shift 3
  printf 'IMAGE=%s\nTRANSITION=%s\n' "$image" "$transition" > "$s3/instances/i-$n/definition.env"
  touch "$s3/instances/i-$n/install"
  # After TRANSITION=reboot, the way back to the memory OS: create /memory-os.true on disk 0.
  # grep without -q: an early exit of grep fails the pipe under pipefail.
  if ! debugfs -R 'ls -p /' "$part" 2>/dev/null | grep '/memory-os.true/' > /dev/null; then
    : > "$dir/empty"
    debugfs -w -R "write $dir/empty /memory-os.true" "$part" > /dev/null 2>&1
    memory_os_true || fail "$n: cannot create memory-os.true"
  fi
  if [ "$transition" = kexec ]; then
    boot -no-reboot "$@"
    expect "ec2-install-boot: installed $image" "Command line: $cmdline" "Welcome to .*$os" "$multi_user"
    memory_os_true || fail "$n: memory-os.true is gone"
  else
    boot "$@"
    expect "ec2-install-boot: installed $image" "Command line: BOOT_IMAGE=/target-vmlinuz $cmdline" "Welcome to .*$os" "$multi_user"
    ! memory_os_true || fail "$n: memory-os.true is still there"
  fi
  [ ! -e "$s3/instances/i-$n/install" ] || fail "$n: install is still in S3"
  echo "PASS: install $image with TRANSITION=$transition: $os reaches multi-user. $(seen | paste -sd '|')"
}

# The product image stays as it is. Only the test's copy of the GRUB file points at the fakes.
cp --sparse=always /out/disk.raw "$dir/disk0"
truncate -s 4G "$dir/disk1"
debugfs -R "dump /grub/grub.cfg $dir/grub.cfg" "$part" 2>/dev/null
env="systemd.setenv=AWS_EC2_METADATA_SERVICE_ENDPOINT=http://10.0.2.2:900$n"
env+=" systemd.setenv=AWS_ENDPOINT_URL_S3=http://10.0.2.2:900$n"
sed -i "s|kho=off|& $env|" "$dir/grub.cfg"
debugfs -w "$part" -f - > /dev/null 2>&1 <<CMDS
rm /grub/grub.cfg
write $dir/grub.cfg /grub/grub.cfg
CMDS
debugfs -R 'cat /grub/grub.cfg' "$part" 2>/dev/null | grep "linux.*$env" > /dev/null || fail "$n: cannot edit grub.cfg"

cmdline='root=LABEL=TARGET_ROOT ro console=ttyS0 selinux=0'
running='/dev/nvme[01]n1 *ext4 *TARGET_ROOT *rw'
multi_user='Reached target .*Multi-User System'
case $1 in
  1-kexec)
    boot -no-reboot
    expect "ec2-install-boot: installed 10.0.2.2:9001/target" "Command line: $cmdline" "$running" "]: i-1"
    [ ! -e $s3/instances/i-1/install ] || fail "install is still in S3"
    memory_os_true || fail "memory-os.true is gone"
    echo "PASS: install with TRANSITION=kexec: the OS on disk 1 runs, install is deleted, memory-os.true stays"
    boot -no-reboot
    expect "no install is pending and disk 1 has an OS" "Command line: $cmdline" "$running"
    refuse "installing"
    echo "PASS: next boot without install: the memory OS boots the OS on disk 1 by kexec"
    ;;
  2-reboot)
    boot
    expect "ec2-install-boot: installed 10.0.2.2:9001/target" "Command line: BOOT_IMAGE=/target-vmlinuz $cmdline" "$running" "]: i-2"
    [ ! -e $s3/instances/i-2/install ] || fail "install is still in S3"
    ! memory_os_true || fail "memory-os.true is still there"
    echo "PASS: install with TRANSITION=reboot: GRUB boots the OS on disk 1, install is deleted, memory-os.true is gone"
    ;;
  3-nothing)
    boot -no-reboot
    expect "disk 1 has no OS: staying in the memory OS" "Reached target multi-user.target"
    echo "PASS: no install and an empty disk 1: it stays in the memory OS and says so"
    ;;
  4-rc-local)
    boot -no-reboot
    expect "RC.LOCAL FROM S3 RAN AS root" "Finished ec2-install-boot.service" "Reached target multi-user.target"
    refuse "running the baked script"
    [ -e $s3/instances/i-4/install ] || fail "install was deleted"
    echo "PASS: an rc.local in S3 runs in place of the baked script"
    ;;
  5-not-bootable)
    boot -no-reboot
    expect "10.0.2.2:9001/empty is not bootable" "FAILED, staying in the memory OS" "Reached target multi-user.target"
    [ -e $s3/instances/i-5/install ] || fail "install was deleted"
    echo "PASS: an image without a kernel: the install fails with the reason, install stays in S3"
    ;;
  6-which-disk)
    truncate -s 1G "$dir/disk2"
    boot -no-reboot -drive "file=$dir/disk2,if=none,id=d2,format=raw" -device nvme,drive=d2,serial=disk2
    expect "cannot tell which disk is disk 1" "FAILED, staying in the memory OS"
    refuse "installing"
    echo "PASS: two more disks without EBS device names: it refuses to choose one to wipe"
    ;;
  # Between them, 7 and 8 convert Rocky 9 and Rocky 10 to Ubuntu and back, each OS once by each transition.
  7-convert-by-kexec)
    published rocky:9 kexec 'Rocky Linux 9'
    # A blank third disk now. Disk 1 has the label TARGET_ROOT, so it is still disk 1.
    truncate -s 1G "$dir/disk2"
    published ubuntu:latest kexec Ubuntu -drive "file=$dir/disk2,if=none,id=d2,format=raw" -device nvme,drive=d2,serial=disk2
    release=$(debugfs -R 'cat /usr/lib/os-release' "$dir/disk1" 2>&1)
    grep -x 'ID=ubuntu' <<< "$release" > /dev/null || fail "disk 1 has no Ubuntu. debugfs says: $release"
    cmp -s -n 1048576 "$dir/disk2" /dev/zero || fail "the blank third disk was written"
    published rocky:10 kexec 'Rocky Linux 10'
    ;;
  8-convert-by-reboot)
    published rocky:10 reboot 'Rocky Linux 10'
    published ubuntu:latest reboot Ubuntu
    published rocky:9 reboot 'Rocky Linux 9'
    ;;
esac
