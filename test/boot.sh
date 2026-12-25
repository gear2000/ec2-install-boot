#!/bin/bash
# Boots disk.raw in QEMU with an empty disk 1, next to a fake metadata service, S3 and registry.
# Cases 7 and 8 install the published Rocky 9, Ubuntu and Rocky 10 boot images one after the other
# on the same disks, 7 by kexec and 8 by reboot. Cases 12 to 15 do the same by switchroot, and mix
# the three transitions. The instance pulls the published images from Docker Hub itself.
# Case 10 makes S3 and the registry unreachable, with the retry limit at 20 seconds.
#   usage: test/boot.sh          the cases in CASES (default all), JOBS at a time (default 2, each takes 2 GB of RAM)
#          test/boot.sh <case>   one case, with the fakes already running
# Each case is one instance: i-1 talks to port 9001, i-10 to port 9010, and so on.
set -euo pipefail
s3=/tmp/s3
all='10-unreachable 1-kexec 2-reboot 3-nothing 4-rc-local 5-not-bootable 6-which-disk 7-convert-by-kexec
  8-convert-by-reboot 9-data-disks 11-switchroot 12-switchroot-ubuntu 13-switchroot-rocky10
  14-switchroot-rocky9 15-mixed 16-no-kernel 17-hold-local'

if [ $# = 0 ]; then
  image() { printf 'IMAGE=10.0.2.2:9001/%s\n' "$1"; }  # 10.0.2.2 is the host, as seen by the guest
  mkdir -p $s3/definitions/{default,web} $s3/instances/i-{1..17}
  image wrong > $s3/definitions/default/definition.env
  image target > $s3/definitions/web/definition.env
  { image target; echo TRANSITION=reboot; } > $s3/instances/i-2/definition.env
  image empty > $s3/instances/i-5/definition.env
  { image target; echo TRANSITION=switchroot; } > $s3/instances/i-11/definition.env
  { image nokernel; echo TRANSITION=switchroot; } > $s3/instances/i-16/definition.env
  { image target; echo TRANSITION=switchroot; } > $s3/instances/i-17/definition.env
  touch $s3/instances/i-{1,2,4,5,6,9,10,11,16,17}/install
  printf '#!/bin/sh\necho "RC.LOCAL FROM S3 RAN AS $(id -un)"\n' > $s3/instances/i-4/rc.local

  fake $s3 /out/target.tar /out/nokernel.tar > /tmp/fake.out 2> /tmp/fake.log &
  until grep -q ready /tmp/fake.out; do
    kill -0 $! || { cat /tmp/fake.log; exit 1; }
    sleep 0.2
  done
  for c in $all; do
    if [ -z "${CASES:-}" ] || [[ " $CASES " = *" ${c%%-*} "* ]]; then echo "$c"; fi
  done | xargs -P "${JOBS:-2}" -n 1 "$0"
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
# The disks of a case take up to a few GB, so they go when the case ends. fail prints the log first.
trap '[ -z "$qemu" ] || kill "$qemu" 2>/dev/null || true; rm -rf "$dir"' EXIT

# bootindex: without it the BIOS boots the disk that answers first, and that is sometimes disk 1.
boot() {  # boot [qemu option]...: start the instance. It keeps its two disks from boot to boot.
  : > "$log"
  qemu-system-x86_64 -enable-kvm -cpu host -m 2048 -display none -serial "file:$log" \
    -drive "file=$dir/disk0,if=none,id=d0,format=raw" -device nvme,drive=d0,serial=disk0,bootindex=1 \
    -drive "file=$dir/disk1,if=none,id=d1,format=raw" -device nvme,drive=d1,serial=disk1 \
    -netdev user,id=n0 -device virtio-net-pci,netdev=n0 "$@" &
  qemu=$!
}

wait_log() {  # wait_log <pattern>: wait until the log has the pattern, and leave the instance running
  for _ in $(seq 600); do
    grep -aq -- "$1" "$log" && return
    kill -0 "$qemu" 2>/dev/null || break
    sleep 1
  done
  fail "$n: the log has no '$1'"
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

clean() { sed 's/\x1b\[[0-9;]*m//g; s/\r//' "$log"; }
seen() {  # seen: the kernel version, command line and OS name of the system that booted last
  local p
  for p in 'Linux version [^ ]*' 'Command line: .*' 'Welcome to .*'; do
    clean | grep -ao -- "$p" | tail -n 1
  done
}

refuse() { ! grep -q -- "$1" "$log" || fail "$n: the log has '$1'"; }
on_disk0() { grep -q "/$1/" <<< "$(debugfs -R 'ls -p /' "$part" 2>/dev/null)"; }

probe() { clean | grep -ao "PROBE $1: .*" | tail -n 1 | sed "s/^PROBE $1: //"; }
# check_probe <OS name> [net]: the probe ran in that OS, on the kernel the memory OS booted, with PID 1
# from disk 1, no failed unit, and nothing left from the memory OS. With "net", the OS also has an
# address of its own DHCP client, and DNS answers.
check_probe() {
  local kernel
  kernel=$(clean | grep -ao 'Linux version [^ ]*' | tail -n 1)
  kernel=${kernel#Linux version }
  [[ "$(probe os)" = *"$1"* ]] || fail "$n: the probe ran in '$(probe os)', not $1"
  [ "$(probe kernel)" = "$kernel" ] || fail "$n: the kernel is '$(probe kernel)', not $kernel"
  [[ "$(probe pid1)" = "systemd /usr/lib/systemd/systemd, on /: yes, systemd "* ]] || fail "$n: PID 1 is '$(probe pid1)'"
  [ "$(probe state)" = running ] || fail "$n: the system is '$(probe state)', failed: $(probe failed)"
  [ "$(probe 'other root')" = none ] || fail "$n: processes in another root: $(probe 'other root')"
  [ "$(probe 'deleted exe')" = 0 ] || fail "$n: processes run a deleted program"
  if [ "${2:-}" = net ]; then
    [[ "$(probe net)" = 10.0.2.15* ]] || fail "$n: the OS has no address: $(probe net)"
    [ -n "$(probe dns)" ] || fail "$n: DNS does not answer in the OS"
  fi
  echo "PROBE $1: $(probe os) | $(probe kernel) | $(probe pid1) | $(probe state) | failed: $(probe failed) | $(probe root) | $(probe modules) | $(probe modprobe)"
  echo "PROBE $1: net: $(probe net) | dns: $(probe dns) | other root: $(probe 'other root') | deleted exe: $(probe 'deleted exe') | $(probe lsm)"
  echo "PROBE $1: processes: $(probe processes)"
  echo "PROBE $1: mem: $(probe mem)"
}

# inject_probe: put the probe on disk 1, for an image that does not have it. The instance was
# turned off with disk 1 mounted, so its journal is replayed first.
inject_probe() {
  local rc=0
  e2fsck -y -E journal_only "$dir/disk1" > /dev/null 2>&1 || rc=$?
  [ "$rc" -le 1 ] || fail "$n: e2fsck of disk 1 ended with $rc"
  debugfs -w "$dir/disk1" -f - > /dev/null 2>&1 <<CMDS
rm /usr/local/sbin/probe
write /probe/probe /usr/local/sbin/probe
rm /etc/systemd/system/probe.service
write /probe/probe.service /etc/systemd/system/probe.service
mkdir /etc/systemd/system/multi-user.target.wants
symlink /etc/systemd/system/multi-user.target.wants/probe.service /etc/systemd/system/probe.service
CMDS
  grep -q probe.service <<< "$(debugfs -R 'ls /etc/systemd/system/multi-user.target.wants' "$dir/disk1" 2>/dev/null)" ||
    fail "$n: cannot put the probe on disk 1"
}

# local_probe <OS name> [pattern]...: a boot without install, with the probe on disk 1. It goes by switchroot.
local_probe() {
  local os=$1
  shift
  inject_probe
  boot -no-reboot
  expect "no install is pending and disk 1 has an OS: booting it by switchroot" "$@" "switching root to the OS on disk 1" \
    "Welcome to .*$os" "$multi_user" "PROBE done"
  refuse "installing"
  check_probe "$os" net
  echo "PASS: a boot without install boots $os on disk 1 by switchroot: $(probe pid1)"
}

# published <tag> <transition> <OS name> [qemu option]...: install docker.io/config0/ec2-boot-image-<tag>
# on the disks of this case, which may already hold another OS, and boot it.
published() {
  local image=docker.io/config0/ec2-boot-image-$1 transition=$2 os=$3
  shift 3
  printf 'IMAGE=%s\nTRANSITION=%s\n' "$image" "$transition" > "$s3/instances/i-$n/definition.env"
  touch "$s3/instances/i-$n/install"
  # After TRANSITION=reboot, the way back to the memory OS: create /memory-os.true on disk 0.
  if ! on_disk0 memory-os.true; then
    : > "$dir/empty"
    debugfs -w -R "write $dir/empty /memory-os.true" "$part" > /dev/null 2>&1
    on_disk0 memory-os.true || fail "$n: cannot create memory-os.true"
  fi
  case $transition in
    kexec)
      boot -no-reboot "$@"
      expect "ec2-install-boot: installed $image" "Command line: $cmdline" "Welcome to .*$os" "$multi_user"
      on_disk0 memory-os.true || fail "$n: memory-os.true is gone" ;;
    reboot)
      boot "$@"
      expect "ec2-install-boot: installed $image" "Command line: BOOT_IMAGE=/target-vmlinuz $cmdline" "Welcome to .*$os" "$multi_user"
      ! on_disk0 memory-os.true || fail "$n: memory-os.true is still there" ;;
    switchroot)
      boot -no-reboot "$@"
      expect "ec2-install-boot: installed $image, to run on the kernel" "switching root to the OS on disk 1" "Welcome to .*$os" "$multi_user"
      refuse "kexec_core: Starting new kernel"
      on_disk0 memory-os.true || fail "$n: memory-os.true is gone"
      ! on_disk0 target-vmlinuz || fail "$n: disk 0 has target-vmlinuz after switchroot" ;;
  esac
  on_disk0 target-installed || fail "$n: disk 0 has no target-installed"
  [ ! -e "$s3/instances/i-$n/install" ] || fail "$n: install is still in S3"
  echo "PASS: install $image with TRANSITION=$transition: $os reaches multi-user. $(seen | paste -sd '|')"
}

# The product image stays as it is. Only the test's copy of the GRUB file points at the fakes.
cp --sparse=always /out/disk.raw "$dir/disk0"
truncate -s 4G "$dir/disk1"
debugfs -R "dump /grub/grub.cfg $dir/grub.cfg" "$part" 2>/dev/null
env="systemd.setenv=AWS_EC2_METADATA_SERVICE_ENDPOINT=http://10.0.2.2:$((9000 + n))"
env+=" systemd.setenv=AWS_ENDPOINT_URL_S3=http://10.0.2.2:$((9000 + n))"
[ "$n" != 10 ] || env+=" systemd.setenv=EC2_INSTALL_BOOT_RETRY_SECONDS=20"
sed -i "s|kho=off|& $env|" "$dir/grub.cfg"
debugfs -w "$part" -f - > /dev/null 2>&1 <<CMDS
rm /grub/grub.cfg
write $dir/grub.cfg /grub/grub.cfg
CMDS
grep -q "linux.*$env" <<< "$(debugfs -R 'cat /grub/grub.cfg' "$part" 2>/dev/null)" || fail "$n: cannot edit grub.cfg"

cmdline='root=LABEL=TARGET_ROOT ro console=ttyS0 selinux=0'
running='/dev/nvme[0-9]n1 *ext4 *TARGET_ROOT *rw'
multi_user='Reached target .*Multi-User System'
unreachable='cannot reach the metadata service, S3 or the registry: trying again in 10 seconds'
switched='switching root to the OS on disk 1'
# data_disk <file> [mkfs.ext4 option]...: a 1 GB disk with an ext4 filesystem that holds the file /marker
data_disk() {
  local file=$1
  shift
  mkdir -p "$dir/data"
  echo "the data" > "$dir/data/marker"
  rm -f "$file"
  truncate -s 1G "$file"
  # The same ext4 features as the install, so that Rocky 9 can check it too.
  mkfs.ext4 -q -O ^orphan_file,^metadata_csum_seed -d "$dir/data" "$@" "$file"
}
case $1 in
  1-kexec)
    # Beside the blank disk 1 there is a disk with a filesystem labelled PERSISTENT. It is not disk 1.
    # The running OS reports /data and its fstab: debugfs on a disk that the guest has mounted can read stale blocks.
    data_disk "$dir/disk2" -L PERSISTENT
    disk2=(-drive "file=$dir/disk2,if=none,id=d2,format=raw" -device "nvme,drive=d2,serial=disk2")
    boot -no-reboot "${disk2[@]}"
    expect "the filesystem labelled PERSISTENT on /dev/nvme[0-9]n1 will be mounted on /data" \
      "ec2-install-boot: installed 10.0.2.2:9001/target" "Command line: $cmdline" "$running" "]: i-1" "DATA: PERSISTENT the data" \
      "FSTAB: LABEL=PERSISTENT /data ext4 defaults,nofail 0 2" "PROBE done"
    [ ! -e $s3/instances/i-1/install ] || fail "install is still in S3"
    on_disk0 memory-os.true || fail "memory-os.true is gone"
    echo "PASS: install with TRANSITION=kexec: the OS on disk 1 runs, install is deleted, memory-os.true stays"
    echo "PASS: a blank disk 1 is used beside a disk with data, and the OS mounts the PERSISTENT filesystem on /data"
    echo "MEMORY after kexec: $(probe mem)"
    boot -no-reboot "${disk2[@]}"
    expect "no install is pending and disk 1 has an OS: booting it by switchroot" "$switched" "$running" "DATA: PERSISTENT the data" "PROBE done"
    refuse "installing"
    check_probe Ubuntu net
    echo "PASS: next boot without install: the memory OS boots the OS on disk 1 by switchroot, /data is mounted, its file is intact"
    ;;
  2-reboot)
    boot
    expect "ec2-install-boot: installed 10.0.2.2:9001/target" "Command line: BOOT_IMAGE=/target-vmlinuz $cmdline" "$running" "]: i-2"
    [ ! -e $s3/instances/i-2/install ] || fail "install is still in S3"
    ! on_disk0 memory-os.true || fail "memory-os.true is still there"
    echo "PASS: install with TRANSITION=reboot: GRUB boots the OS on disk 1, install is deleted, memory-os.true is gone"
    ;;
  3-nothing)
    boot -no-reboot
    # QEMU cannot reach 169.254.169.123, so timesyncd says it timed out.
    wait_log 'systemd-timesyncd.* 169\.254\.169\.123:123'
    expect "disk 1 has no OS: staying in the memory OS" "Reached target multi-user.target"
    echo "PASS: no install and an empty disk 1: it stays in the memory OS and says so, and asks 169.254.169.123 for the time"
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
    echo "PASS: an image without a kernel and TRANSITION=kexec: the install fails with the reason, install stays in S3"
    echo TRANSITION=switchroot >> $s3/instances/i-5/definition.env
    boot -no-reboot
    expect "10.0.2.2:9001/empty has no init: /sbin/init is missing on disk 1" "FAILED, staying in the memory OS" "Reached target multi-user.target"
    refuse "$switched"
    [ -e $s3/instances/i-5/install ] || fail "install was deleted"
    ! on_disk0 target-installed || fail "disk 0 has target-installed"
    echo "PASS: an image without an init and TRANSITION=switchroot: it fails before the switch, install stays in S3"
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
    # Ubuntu booted from a disk labelled TARGET_ROOT and the third disk is still blank, so Ubuntu is on disk 1.
    cmp -s -n 1048576 "$dir/disk2" /dev/zero || fail "the blank third disk was written"
    published rocky:10 kexec 'Rocky Linux 10'
    ;;
  8-convert-by-reboot)
    published rocky:10 reboot 'Rocky Linux 10'
    published ubuntu:latest reboot Ubuntu
    published rocky:9 reboot 'Rocky Linux 9'
    ;;
  9-data-disks)
    # refused <what>: disk 1 has <what> and no label TARGET_ROOT. The install must leave it as it is.
    refused() {
      local sum
      sum=$(sha256sum < "$dir/disk1")
      boot -no-reboot
      expect "no disk to install on: /dev/nvme[0-9]n1 has data and not the label TARGET_ROOT" "FAILED, staying in the memory OS"
      refuse "installing"
      [ "$(sha256sum < "$dir/disk1")" = "$sum" ] || fail "$n: disk 1 with $1 changed"
      [ -e $s3/instances/i-9/install ] || fail "$n: install was deleted"
      echo "PASS: a disk 1 with $1 and without the label TARGET_ROOT is refused, and stays byte-identical"
    }
    data_disk "$dir/disk1"
    refused "a filesystem"
    rm "$dir/disk1"
    truncate -s 1G "$dir/disk1"
    echo 'type=83' | sfdisk -q "$dir/disk1"
    refused "only a partition table"
    ;;
  10-unreachable)
    # S3 answers 503: the script tries again, and goes on when S3 answers again.
    touch $s3/instances/i-10/S3-IS-DOWN
    boot -no-reboot
    wait_log "$unreachable"
    rm $s3/instances/i-10/S3-IS-DOWN
    expect "StatusCode: 503" "$unreachable" "ec2-install-boot: installed 10.0.2.2:9001/target" "Command line: $cmdline" "$running"
    refuse "FAILED"
    echo "PASS: S3 answers 503: the script says so, tries again, and installs when S3 answers"
    # S3 answers 503 for longer than the limit: the instance reboots, and boots the memory OS again.
    touch $s3/instances/i-10/S3-IS-DOWN $s3/instances/i-10/install
    boot
    expect "StatusCode: 503" "$unreachable" "$unreachable" "not reachable for 20 seconds: rebooting" \
      "reboot: Restarting system" "Booting the memory OS"
    refuse "FAILED"
    echo "PASS: S3 answers 503 for longer than the limit: the instance reboots into the memory OS"
    # The registry cannot be reached during an install: the same. Nothing listens on port 9.
    rm $s3/instances/i-10/S3-IS-DOWN
    echo 'IMAGE=10.0.2.2:9/nothing' > $s3/instances/i-10/definition.env
    boot
    expect "installing 10.0.2.2:9/nothing" "connection refused" "$unreachable" "installing 10.0.2.2:9/nothing" \
      "not reachable for 20 seconds: rebooting" "reboot: Restarting system" "Booting the memory OS"
    refuse "FAILED"
    [ -e $s3/instances/i-10/install ] || fail "install was deleted"
    echo "PASS: the registry cannot be reached during an install: the script tries again, then reboots; install stays in S3"
    ;;
  11-switchroot)
    # The same image as case 1, on a machine of the same size, so that the memory can be compared.
    boot -no-reboot
    expect "ec2-install-boot: installed 10.0.2.2:9001/target, to run on the kernel" "$switched" "Welcome to .*Ubuntu" "$running" "]: i-11" "PROBE done"
    refuse "kexec_core: Starting new kernel"
    [ ! -e $s3/instances/i-11/install ] || fail "install is still in S3"
    on_disk0 memory-os.true || fail "memory-os.true is gone"
    ! on_disk0 target-vmlinuz || fail "disk 0 has target-vmlinuz"
    check_probe Ubuntu net
    echo "PASS: install with TRANSITION=switchroot: the OS on disk 1 runs on the kernel of the memory OS, install is deleted, memory-os.true stays"
    echo "MEMORY after switchroot: $(probe mem)"
    local_probe Ubuntu
    echo "MEMORY after switchroot without install: $(probe mem)"
    ;;
  12-switchroot-ubuntu)
    published ubuntu:latest switchroot Ubuntu
    local_probe Ubuntu
    ;;
  13-switchroot-rocky10)
    published rocky:10 switchroot 'Rocky Linux 10'
    local_probe 'Rocky Linux 10'
    ;;
  14-switchroot-rocky9)
    published rocky:9 switchroot 'Rocky Linux 9'
    local_probe 'Rocky Linux 9'
    ;;
  15-mixed)
    # kexec, switchroot, reboot and switchroot on the same disks. Rocky 9 has no modules for the kernel
    # of the memory OS, so the boot without install after its kexec install copies them.
    published rocky:9 kexec 'Rocky Linux 9'
    local_probe 'Rocky Linux 9' "copied the modules of the kernel"
    [ -n "$(probe modprobe)" ] || fail "$n: no module could be loaded"
    echo "PASS: a boot without install after a kexec install: switchroot, with the modules copied and loadable: $(probe modprobe)"
    published ubuntu:latest switchroot Ubuntu
    published rocky:10 reboot 'Rocky Linux 10'
    published ubuntu:latest switchroot Ubuntu
    ;;
  16-no-kernel)
    boot -no-reboot
    expect "copied the modules of the kernel" "ec2-install-boot: installed 10.0.2.2:9001/nokernel, to run on the kernel" "$switched" \
      "Welcome to .*Ubuntu" "PROBE done"
    check_probe Ubuntu
    [ -n "$(probe modprobe)" ] || fail "$n: no module could be loaded"
    echo "PASS: an image without a kernel installs and boots with TRANSITION=switchroot, with the modules of the memory OS: $(probe modprobe)"
    ;;
  17-hold-local)
    boot -no-reboot
    expect "ec2-install-boot: installed 10.0.2.2:9001/target" "$switched" "$running"
    # hold beside install: nothing is written, not even on disk 0.
    touch $s3/instances/i-17/{install,hold}
    sum0=$(sha256sum < "$dir/disk0") sum1=$(sha256sum < "$dir/disk1")
    boot -no-reboot
    expect "hold is in S3: staying in the memory OS" "Reached target multi-user.target"
    refuse "installing"
    refuse "$switched"
    [ "$(sha256sum < "$dir/disk0")" = "$sum0" ] || fail "disk 0 changed with hold"
    [ "$(sha256sum < "$dir/disk1")" = "$sum1" ] || fail "disk 1 changed with hold"
    [ -e $s3/instances/i-17/install ] && [ -e $s3/instances/i-17/hold ] || fail "hold or install was deleted"
    echo "PASS: hold beside install: it stays in the memory OS, disk 0 and disk 1 stay byte-identical, both files stay in S3"
    # local beside install: disk 1 boots, and install stays.
    rm $s3/instances/i-17/hold
    touch $s3/instances/i-17/local
    boot -no-reboot
    expect "local is in S3, install is left there and ignored, and disk 1 has an OS: booting it by switchroot" "$switched" "$running" "]: i-17"
    refuse "installing"
    [ -e $s3/instances/i-17/install ] && [ -e $s3/instances/i-17/local ] || fail "local or install was deleted"
    echo "PASS: local beside install: the OS on disk 1 boots by switchroot, install and local stay in S3"
    ;;
esac
