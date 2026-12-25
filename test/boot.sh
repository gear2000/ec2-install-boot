#!/bin/bash
# Boots disk.raw in QEMU next to a fake metadata service, S3 and registry, through the three stages.
# QEMU runs with -no-reboot, so each boot of a stage is one run: a reboot ends it.
#   usage: test/boot.sh          the cases in CASES (default all), JOBS at a time (default 2, each takes 2 GB of RAM)
#          test/boot.sh <case>   one case, with the fakes already running
# CASES picks cases by number: "2" runs 2a, 2b and 2c. Case k in the list below is the instance
# i-k, which talks to port 9000+k.
# The pairs: stage 1 from the fake registry, built by "task qemu" from the boot images ROCKY and
# UBUNTU (commit tags on Docker Hub), and stage 2 those same images, pulled by the instance itself.
# The pair "local" is stage 1 of Ubuntu and the test image nokernel, both from the fake registry.
set -euo pipefail
s3=/tmp/s3
all='1-fresh 2a-rocky10 2b-ubuntu 2c-rocky9 3-reboot 4-hold 5-reinstall 6-local 7-corrupt 8-no-stage1-image
  9-killed-write 10-kexec 11-memory 12-free 13-rc-local 14-no-init 15-which-disk 16-data-disks 17-unreachable'

if [ $# = 0 ]; then
  mkdir -p $s3/definitions $s3/instances/i-{1..30}
  # memwatch.img: a second initramfs for stage 0 in case 11. It reports MemAvailable every second.
  mkdir -p /tmp/memwatch/etc/systemd/system/sysinit.target.wants
  cat > /tmp/memwatch/etc/systemd/system/memwatch.service <<'EOF'
[Unit]
Description=Report MemAvailable every second, for the test
DefaultDependencies=no

[Service]
ExecStart=/bin/sh -c 'while :; do echo "MEMWATCH $(grep MemAvailable /proc/meminfo)"; sleep 1; done'
EOF
  ln -s ../memwatch.service /tmp/memwatch/etc/systemd/system/sysinit.target.wants/
  (cd /tmp/memwatch && find . | cpio -o -H newc --quiet) > /tmp/memwatch.img

  fake $s3 /out/images > /tmp/fake.out 2> /tmp/fake.log &
  until grep -q ready /tmp/fake.out; do
    kill -0 $! || { cat /tmp/fake.log; exit 1; }
    sleep 0.2
  done
  for c in $all; do
    if [ -z "${CASES:-}" ] || [[ " $CASES " = *" ${c%%[a-z-]*} "* ]]; then echo "$c"; fi
  done | xargs -P "${JOBS:-2}" -n 1 "$0"
  exit
fi

n=0
for c in $all; do
  n=$((n + 1))
  [ "$c" != "$1" ] || break
done
id=i-$n
dir=$(mktemp -d)
log=$dir/serial.log
part="$dir/disk0?offset=1048576"
qemu=

name=$1
fail() {
  [ -s "$log" ] || echo "the machine printed nothing on the serial console"
  cat "$log"
  echo "FAIL: $name: $*" >&2
  exit 1
}
# The disks of a case take up to a few GB, so they go when the case ends. fail prints the log first.
trap '[ -z "$qemu" ] || kill "$qemu" 2>/dev/null || true; rm -rf "$dir"' EXIT

# bootindex: without it the BIOS boots the disk that answers first, and that is sometimes disk 1.
boot() {  # boot [qemu option]...: start the instance. It keeps its disks from boot to boot.
  : > "$log"
  qemu-system-x86_64 -enable-kvm -cpu host -m 2048 -display none -no-reboot -serial "file:$log" \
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

stop() {  # stop: turn the instance off
  kill "$qemu" 2>/dev/null || true
  wait "$qemu" 2>/dev/null || true
  qemu=
}

# expect <pattern>...: wait until the patterns are in the log in this order, then turn the instance off.
expect() {
  for _ in $(seq 900); do
    in_order "$@" && break
    grep -q 'Kernel panic' "$log" && break
    [[ "$*" != *FAILED* ]] && grep -q 'FAILED, staying in stage 0' "$log" && break
    kill -0 "$qemu" 2>/dev/null || break
    sleep 1
  done
  stop
  in_order "$@" || fail "the log has no '$missing' after the patterns before it"
}

# rebooted <pattern>...: wait until the instance reboots, which ends QEMU, and check the log.
rebooted() {
  for _ in $(seq 900); do
    kill -0 "$qemu" 2>/dev/null || break
    grep -q 'Kernel panic' "$log" && break
    [[ "$*" != *FAILED* ]] && grep -q 'FAILED, staying in stage 0' "$log" && break
    sleep 1
  done
  kill -0 "$qemu" 2>/dev/null && fail "the instance did not reboot"
  stop
  grep -q 'reboot: Restarting system' "$log" || fail "QEMU ended without a reboot"
  in_order "$@" || fail "the log has no '$missing' after the patterns before it"
}

wait_log() {  # wait_log <pattern>: wait until the log has the pattern, and leave the instance running
  for _ in $(seq 900); do
    grep -aq -- "$1" "$log" && return
    kill -0 "$qemu" 2>/dev/null || break
    sleep 1
  done
  fail "the log has no '$1'"
}

refuse() { ! grep -q -- "$1" "$log" || fail "the log has '$1'"; }
clean() { sed 's/\x1b\[[0-9;]*m//g; s/\r//' "$log"; }
on_disk0() { grep -q "/$1/" <<< "$(debugfs -R 'ls -p /' "$part" 2>/dev/null)"; }
flag() { debugfs -R 'cat /stage0.true' "$part" 2>/dev/null; }

probe() { clean | grep -ao "PROBE $1: .*" | tail -n 1 | sed "s/^PROBE $1: //"; }
# check_probe <OS name> [net]: the probe ran in that OS, on the kernel that booted last (that of
# stage 1 after a switch root), with PID 1 from disk 1, no failed unit, / read-write, and nothing
# left of stage 1. With "net", the OS also has an address of its own DHCP client, and DNS answers.
check_probe() {
  local kernel
  kernel=$(clean | grep -ao 'Linux version [^ ]*' | tail -n 1)
  kernel=${kernel#Linux version }
  [[ "$(probe os)" = *"$1"* ]] || fail "the probe ran in '$(probe os)', not $1"
  [ "$(probe kernel)" = "$kernel" ] || fail "the kernel is '$(probe kernel)', not $kernel"
  [[ "$(probe pid1)" = "systemd /usr/lib/systemd/systemd, on /: yes, systemd "* ]] || fail "PID 1 is '$(probe pid1)'"
  [ "$(probe state)" = running ] || fail "the system is '$(probe state)', failed: $(probe failed)"
  [[ "$(probe root | tr -s " ")" = "/dev/nvme"*" ext4 TARGET_ROOT rw,"* ]] || fail "/ is '$(probe root)'"
  [ "$(probe 'other root')" = none ] || fail "processes in another root: $(probe 'other root')"
  [ "$(probe 'deleted exe')" = 0 ] || fail "processes run a deleted program"
  [ "$(probe hostname)" = "$id" ] || fail "the host name is '$(probe hostname)'"
  if [ "${2:-}" = net ]; then
    [[ "$(probe net)" = 10.0.2.15* ]] || fail "the OS has no address: $(probe net)"
    [ -n "$(probe dns)" ] || fail "DNS does not answer in the OS"
  fi
  echo "PROBE $1: $(probe os) | $(probe kernel) | $(probe pid1) | $(probe state) | failed: $(probe failed) | $(probe root) | $(probe modules)"
  echo "PROBE $1: net: $(probe net) | dns: $(probe dns) | other root: $(probe 'other root') | $(probe lsm)"
  echo "PROBE $1: processes: $(probe processes)"
  echo "PROBE $1: free -m: $(probe free)"
}

# inject_probe: put the probe on disk 1, for an image that does not have it. The journal of a disk
# 1 whose instance was turned off is replayed first.
inject_probe() {
  local rc=0
  e2fsck -y -E journal_only "$dir/disk1" > /dev/null 2>&1 || rc=$?
  [ "$rc" -le 1 ] || fail "e2fsck of disk 1 ended with $rc"
  debugfs -w "$dir/disk1" -f - > /dev/null 2>&1 <<CMDS
rm /usr/local/sbin/probe
write /probe/probe /usr/local/sbin/probe
rm /etc/systemd/system/probe.service
write /probe/probe.service /etc/systemd/system/probe.service
mkdir /etc/systemd/system/multi-user.target.wants
symlink /etc/systemd/system/multi-user.target.wants/probe.service /etc/systemd/system/probe.service
CMDS
  grep -q probe.service <<< "$(debugfs -R 'ls /etc/systemd/system/multi-user.target.wants' "$dir/disk1" 2>/dev/null)" ||
    fail "cannot put the probe on disk 1"
}

stage0='Command line: BOOT_IMAGE=/stage0-vmlinuz'
stage1='Command line: BOOT_IMAGE=/stage1-vmlinuz'
switched='switching root to stage 2 on disk 1'
multi_user='Reached target .*Multi-User System'
unreachable='cannot reach the metadata service, S3 or the registry: trying again in 10 seconds'
registry=10.0.2.2:$((9000 + n))  # its own port, so that SLOW slows only this instance

# pair <name> [transition]: the definition of this instance asks for that pair of stage 1 and stage 2.
pair() {
  case $1 in
    rocky10) stage1_image=$registry/stage1-rocky10 stage2_image=$ROCKY-10 os='Rocky Linux 10' ;;
    rocky9) stage1_image=$registry/stage1-rocky9 stage2_image=$ROCKY-9 os='Rocky Linux 9' ;;
    ubuntu) stage1_image=$registry/stage1-ubuntu stage2_image=$UBUNTU os=Ubuntu ;;
    local) stage1_image=$registry/stage1-ubuntu stage2_image=$registry/nokernel os=Ubuntu ;;
  esac
  printf 'STAGE1_IMAGE=%s\nSTAGE2_IMAGE=%s\n' "$stage1_image" "$stage2_image" > "$s3/instances/$id/definition.env"
  [ -z "${2:-}" ] || echo "TRANSITION=$2" >> "$s3/instances/$id/definition.env"
}

# install_in_stage0 [qemu option]...: boot with install in S3 and the flag set. Stage 0 installs both
# stages, deletes install, removes the flag and reboots.
install_in_stage0() {
  touch "$s3/instances/$id/install"
  boot "$@"
  rebooted "$stage0" "writing the stage 1 files of $stage1_image to disk 0" "wrote the stage 1 files of $stage1_image" \
    "installing $stage2_image on /dev/nvme" "installed $stage2_image" "deleted install in S3" \
    "both stages are installed: rebooting into stage 1"
  [ ! -e "$s3/instances/$id/install" ] || fail "install is still in S3"
  ! on_disk0 stage0.true || fail "stage0.true is still on disk 0"
  on_disk0 stage1-vmlinuz && on_disk0 stage1-initrd.img || fail "disk 0 has no stage 1"
  ! on_disk0 stage1.new || fail "disk 0 still has stage1.new"
}

# to_stage2 <why> [pattern]...: boot stage 1, which boots stage 2 by switch root, up to the probe.
to_stage2() {
  local why=$1
  shift
  inject_probe
  boot
  expect "$stage1" "$why: booting stage 2, $stage2_image, by switchroot" "$@" "$switched" "Welcome to .*$os" "$multi_user" "PROBE done"
  refuse "$stage0"
  check_probe "$os" net
}

# hands_over <why>: boot stage 1, which creates the flag and reboots.
hands_over() {
  boot
  rebooted "$stage1" "$1" "handing over to stage 0: rebooting"
  on_disk0 stage0.true || fail "no stage0.true on disk 0"
  [ -z "$(flag)" ] || fail "stage0.true is not empty: $(flag)"
}

# The product image stays as it is. Only the test's copy of the GRUB file points at the fakes.
cp --sparse=always /out/disk.raw "$dir/disk0"
truncate -s 4G "$dir/disk1"
debugfs -R "dump /grub/grub.cfg $dir/grub.cfg" "$part" 2>/dev/null
env="systemd.setenv=AWS_EC2_METADATA_SERVICE_ENDPOINT=http://10.0.2.2:$((9000 + n))"
env+=" systemd.setenv=AWS_ENDPOINT_URL_S3=http://10.0.2.2:$((9000 + n))"
[ "$1" != 17-unreachable ] || env+=" systemd.setenv=EC2_INSTALL_BOOT_RETRY_SECONDS=20"
sed -i "s|kho=off|& $env|" "$dir/grub.cfg"
[ "$1" != 11-memory ] || sed -i 's|initrd /stage0-initrd.img|& /memwatch.img|' "$dir/grub.cfg"
debugfs -w "$part" -f - > /dev/null 2>&1 <<CMDS
rm /grub/grub.cfg
write $dir/grub.cfg /grub/grub.cfg
write /tmp/memwatch.img /memwatch.img
CMDS
[ "$(grep -c "linux.*$env" <<< "$(debugfs -R 'cat /grub/grub.cfg' "$part" 2>/dev/null)")" = 2 ] || fail "cannot edit grub.cfg"
on_disk0 stage0.true && ! on_disk0 stage1-vmlinuz || fail "disk.raw must have the flag and no stage 1"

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

# pair_case <pair>: install the pair on a new machine, boot it, and check that stage 2 runs on the
# kernel of stage 1, which is its own: no modules had to be copied.
pair_case() {
  pair "$1"
  install_in_stage0
  to_stage2 "nothing is pending in S3"
  refuse "copied the modules"
  echo "PASS: install the $1 pair: stage 1 written, disk 1 installed, install deleted, flag removed, stage 1 switches root to $os on its kernel $(probe kernel)"
}

memwatch() {  # memwatch <from> <to>: the lowest MemAvailable in kB between two lines of the log
  clean | awk -v from="$1" -v to="$2" 'index($0, from) {on = 1}
    on && /MEMWATCH MemAvailable:/ {v = $(NF - 1) + 0; if (min == "" || v < min) min = v}
    on && index($0, to) {exit} END {print min}'
}

case $1 in
  1-fresh)
    boot
    # QEMU cannot reach 169.254.169.123, so timesyncd says it timed out.
    wait_log 'systemd-timesyncd.* 169\.254\.169\.123:123'
    expect "$stage0" "nothing is pending in S3, and disk 0 has no stage 1: staying in stage 0" "Reached target multi-user.target"
    on_disk0 stage0.true || fail "the flag is gone"
    echo "PASS: a new disk 0 and nothing in S3: stage 0 stays in memory and says so, and asks 169.254.169.123 for the time"
    ;;
  2a-rocky10) pair_case rocky10 ;;
  2b-ubuntu) pair_case ubuntu ;;
  2c-rocky9) pair_case rocky9 ;;
  3-reboot)
    # Beside the blank disk 1 there is a disk with a filesystem labelled PERSISTENT. It is not disk 1.
    data_disk "$dir/disk2" -L PERSISTENT
    disk2=(-drive "file=$dir/disk2,if=none,id=d2,format=raw" -device "nvme,drive=d2,serial=disk2")
    pair local
    install_in_stage0 "${disk2[@]}"
    grep -q "the filesystem labelled PERSISTENT on /dev/nvme[0-9]n1 will be mounted on /data" "$log" || fail "no PERSISTENT"
    inject_probe
    boot "${disk2[@]}"
    expect "$stage1" "copied the modules of the kernel" "$switched" "PROBE done"
    check_probe Ubuntu net
    [ "$(probe data)" = "PERSISTENT the data" ] || fail "/data is '$(probe data)'"
    [[ "$(probe fstab)" = *"LABEL=PERSISTENT /data ext4 defaults,nofail 0 2;"* ]] || fail "fstab: $(probe fstab)"
    echo "PASS: a stage 2 without modules of its own gets those of stage 1, and mounts the PERSISTENT filesystem on /data"
    boot "${disk2[@]}"
    expect "$stage1" "nothing is pending in S3: booting stage 2" "$switched" "PROBE done"
    refuse "$stage0"
    refuse "copied the modules"
    check_probe Ubuntu net
    [ "$(probe data)" = "PERSISTENT the data" ] || fail "/data is '$(probe data)'"
    echo "PASS: the reboot of an installed machine: stage 1, then stage 2. Stage 0 never runs. /data keeps its file"
    ;;
  4-hold)
    pair local
    install_in_stage0
    to_stage2 "nothing is pending in S3"
    touch "$s3/instances/$id/hold"
    sum1=$(sha256sum < "$dir/disk1")
    hands_over "hold is in S3"
    boot
    expect "$stage0" "hold is in S3: staying in stage 0. No disk is touched" "Reached target multi-user.target"
    refuse "installing"
    [ "$(sha256sum < "$dir/disk1")" = "$sum1" ] || fail "disk 1 changed with hold"
    on_disk0 stage0.true || fail "the flag is gone"
    echo "PASS: hold on an installed machine: stage 1 sets the flag, stage 0 holds, disk 1 stays byte-identical"
    rm "$s3/instances/$id/hold"
    boot
    rebooted "$stage0" "nothing is pending in S3: rebooting into stage 1"
    ! on_disk0 stage0.true || fail "the flag is still there"
    to_stage2 "nothing is pending in S3"
    echo "PASS: hold removed: stage 0 removes the flag, stage 1 boots stage 2 again"
    ;;
  5-reinstall)
    pair rocky10
    install_in_stage0
    to_stage2 "nothing is pending in S3"
    pair ubuntu
    touch "$s3/instances/$id/install"
    hands_over "install is in S3"
    install_in_stage0
    to_stage2 "nothing is pending in S3"
    echo "PASS: install on a machine with Rocky Linux 10: stage 1 sets the flag, stage 0 installs both stages, it ends in Ubuntu"
    ;;
  6-local)
    pair local
    install_in_stage0
    touch "$s3/instances/$id/"{local,install}
    to_stage2 "local is in S3, install is left there"
    [ -e "$s3/instances/$id/install" ] || fail "install was deleted"
    echo "PASS: local beside install: stage 1 boots stage 2, install stays in S3"
    touch "$s3/instances/$id/hold"
    hands_over "hold is in S3"
    boot
    expect "$stage0" "hold is in S3: staying in stage 0" "Reached target multi-user.target"
    echo "PASS: hold beside local and install: stage 1 hands over, stage 0 holds"
    # local beats install in stage 0 too: stage 0 does not wipe disk 1, and boots stage 1.
    rm "$s3/instances/$id/hold"
    boot
    rebooted "$stage0" "local is in S3, install is left there and ignored: rebooting into stage 1"
    refuse "installing"
    to_stage2 "local is in S3, install is left there"
    [ -e "$s3/instances/$id/install" ] && [ -e "$s3/instances/$id/local" ] || fail "local or install was deleted"
    echo "PASS: local and install in stage 0: no install, stage 1, stage 2"
    ;;
  7-corrupt)
    pair local
    install_in_stage0
    debugfs -w -R 'unlink /usr' "$dir/disk1" > /dev/null 2>&1
    boot
    rebooted "$stage1" "the OS on disk 1 has no init: /sbin/init is missing on disk 1" \
      "handing over to stage 0 because the OS on disk 1 has no init"
    [[ "$(flag)" = "the OS on disk 1 has no init"* ]] || fail "the flag has no reason: '$(flag)'"
    boot
    expect "$stage0" "stage 1 could not boot stage 2: the OS on disk 1 has no init" "staying in stage 0" "Reached target multi-user.target"
    on_disk0 stage0.true && [ -z "$(flag)" ] || fail "the flag is not empty, or gone"
    echo "PASS: a stage 2 without /usr: stage 1 hands over with the reason, and the machine ends in stage 0, which says why"
    install_in_stage0
    to_stage2 "nothing is pending in S3"
    echo "PASS: install repairs it"
    ;;
  8-no-stage1-image)
    printf 'STAGE2_IMAGE=%s/nokernel\n' $registry > "$s3/instances/$id/definition.env"
    touch "$s3/instances/$id/install"
    sum0=$(sha256sum < "$dir/disk0") sum1=$(sha256sum < "$dir/disk1")
    boot
    expect "$stage0" "install is in S3, but there is no STAGE1_IMAGE in instances/$id/definition.env. Nothing was written" \
      "FAILED, staying in stage 0" "Reached target multi-user.target"
    [ "$(sha256sum < "$dir/disk0")" = "$sum0" ] && [ "$(sha256sum < "$dir/disk1")" = "$sum1" ] || fail "a disk changed"
    [ -e "$s3/instances/$id/install" ] || fail "install was deleted"
    echo "PASS: install without STAGE1_IMAGE: nothing is written, the error is on the console, it stays in stage 0"
    ;;
  9-killed-write)
    pair local
    install_in_stage0
    pair rocky10
    touch "$s3/instances/$id/install"
    hands_over "install is in S3"
    # The registry sends slowly, and the instance is killed in the middle of the stage 1 write.
    touch "$s3/instances/$id/SLOW"
    boot
    wait_log "writing the stage 1 files of $stage1_image to disk 0"
    sleep 15
    kill -KILL "$qemu"
    wait "$qemu" 2>/dev/null || true
    qemu=
    refuse "wrote the stage 1 files"
    rm "$s3/instances/$id/SLOW"
    boot
    wait_log "$stage0"
    echo "PASS: after the kill in the middle of the stage 1 write, disk 0 still boots stage 0"
    stop
    install_in_stage0
    to_stage2 "nothing is pending in S3"
    echo "PASS: the install runs again and ends in $os"
    ;;
  10-kexec)
    # Stage 1 of Rocky Linux 10 and stage 2 Ubuntu: the kernels differ, so the transition is kexec.
    pair rocky10 kexec
    stage2_image=$UBUNTU os=Ubuntu
    sed -i "s|^STAGE2_IMAGE=.*|STAGE2_IMAGE=$stage2_image|" "$s3/instances/$id/definition.env"
    install_in_stage0
    inject_probe
    boot
    expect "$stage1" "booting stage 2, $stage2_image, by kexec" "kexec_core: Starting new kernel" \
      "Command line: root=LABEL=TARGET_ROOT ro console=ttyS0 selinux=0" "Welcome to .*Ubuntu" "PROBE done"
    refuse "$switched"
    check_probe Ubuntu net
    first=$(clean | grep -ao 'Linux version [^ ]*' | head -n 1)
    [ "${first#Linux version }" != "$(probe kernel)" ] || fail "the kernel did not change"
    echo "PASS: TRANSITION=kexec: stage 1 on ${first#Linux version } loads the kernel of stage 2, $(probe kernel), and Ubuntu runs on it"
    ;;
  11-memory)
    # Stage 2 is nokernel with 3 GB of random data more: more than the RAM of the instance.
    rm "$dir/disk1"
    truncate -s 8G "$dir/disk1"
    pair local
    stage2_image=$registry/big
    sed -i "s|^STAGE2_IMAGE=.*|STAGE2_IMAGE=$stage2_image|" "$s3/instances/$id/definition.env"
    install_in_stage0
    total=$(clean | grep -ao 'Memory: [0-9]*K/[0-9]*K available' | head -n 1)
    echo "MEMORY: $total. Lowest MemAvailable before the stage 1 write:" \
      "$(memwatch "$stage0" 'writing the stage 1 files') kB, during the stage 1 write: $(memwatch 'writing the stage 1 files' 'wrote the stage 1 files') kB," \
      "during the install of stage 2: $(memwatch 'installing ' "installed $stage2_image") kB"
    to_stage2 "nothing is pending in S3"
    echo "PASS: an image of more than 3 GB, more than the RAM, installs and boots"
    # A disk 1 of 2 GB is too small.
    rm "$dir/disk1"
    truncate -s 2G "$dir/disk1"
    touch "$s3/instances/$id/install"
    hands_over "install is in S3"
    boot
    # Thousands of tar errors delay the journal's copy of the lines of boot.sh on the console, so
    # multi-user.target can come before them.
    wait_log "Reached target multi-user.target"
    expect "$stage0" "installing $stage2_image" "disk 1 (/dev/nvme[0-9]n1) is too small for $stage2_image" \
      "FAILED, staying in stage 0"
    [ -e "$s3/instances/$id/install" ] || fail "install was deleted"
    echo "PASS: an image larger than disk 1 fails and says that disk 1 is too small"
    ;;
  12-free)
    pair local
    install_in_stage0
    to_stage2 "nothing is pending in S3"
    read -r _ total _ used _ free _ available _ <<< "$(probe free)"
    [ "$available" -gt $((total * 80 / 100)) ] || fail "only $available of $total MB are available: $(probe free)"
    echo "PASS: free -m in stage 2 after the switch root, on 2048 MB of RAM: $(probe free). Stage 1 is gone from RAM"
    ;;
  13-rc-local)
    printf '#!/bin/sh\necho "RC.LOCAL FROM S3 RAN AS $(id -un)"\n' > "$s3/instances/$id/rc.local"
    pair local
    touch "$s3/instances/$id/install"
    boot
    expect "$stage0" "RC.LOCAL FROM S3 RAN AS root" "Finished ec2-install-boot.service" "Reached target multi-user.target"
    refuse "running the baked script"
    [ -e "$s3/instances/$id/install" ] || fail "install was deleted"
    echo "PASS: an rc.local in S3 runs in stage 0 in place of the baked script"
    ;;
  14-no-init)
    pair local
    stage2_image=$registry/empty
    sed -i "s|^STAGE2_IMAGE=.*|STAGE2_IMAGE=$stage2_image|" "$s3/instances/$id/definition.env"
    touch "$s3/instances/$id/install"
    boot
    expect "$stage0" "$stage2_image has no init: /sbin/init is missing on disk 1" "FAILED, staying in stage 0" "Reached target multi-user.target"
    [ -e "$s3/instances/$id/install" ] && on_disk0 stage0.true || fail "install or the flag is gone"
    echo "PASS: a stage 2 without an init: the install fails before the flag goes, install stays in S3"
    pair local kexec
    boot
    expect "$stage0" "nokernel cannot be booted by kexec: /boot has no vmlinuz" "FAILED, staying in stage 0"
    [ -e "$s3/instances/$id/install" ] && on_disk0 stage0.true || fail "install or the flag is gone"
    echo "PASS: TRANSITION=kexec and a stage 2 without a kernel: the install fails, install stays in S3"
    ;;
  15-which-disk)
    pair local
    touch "$s3/instances/$id/install"
    truncate -s 1G "$dir/disk2"
    boot -drive "file=$dir/disk2,if=none,id=d2,format=raw" -device nvme,drive=d2,serial=disk2
    expect "cannot tell which disk is disk 1" "FAILED, staying in stage 0"
    refuse "installing"
    echo "PASS: two blank disks without EBS device names: it refuses to choose one to wipe"
    ;;
  16-data-disks)
    pair local
    touch "$s3/instances/$id/install"
    # refused <what>: disk 1 has <what> and no label TARGET_ROOT. The install must leave it as it is.
    refused() {
      local sum
      sum=$(sha256sum < "$dir/disk1")
      boot
      expect "no disk to install on: /dev/nvme[0-9]n1 has data and not the label TARGET_ROOT" "FAILED, staying in stage 0"
      refuse "installing"
      [ "$(sha256sum < "$dir/disk1")" = "$sum" ] || fail "disk 1 with $1 changed"
      [ -e "$s3/instances/$id/install" ] || fail "install was deleted"
      echo "PASS: a disk 1 with $1 and without the label TARGET_ROOT is refused, and stays byte-identical"
    }
    data_disk "$dir/disk1"
    refused "a filesystem"
    rm "$dir/disk1"
    truncate -s 1G "$dir/disk1"
    echo 'type=83' | sfdisk -q "$dir/disk1"
    refused "only a partition table"
    ;;
  17-unreachable)
    pair local
    # S3 answers 503: stage 0 says so, tries again, and installs when S3 answers again.
    touch "$s3/instances/$id/"{S3-IS-DOWN,install}
    boot
    wait_log "$unreachable"
    rm "$s3/instances/$id/S3-IS-DOWN"
    rebooted "$stage0" "StatusCode: 503" "$unreachable" "installed $stage2_image" "rebooting into stage 1"
    refuse "FAILED"
    echo "PASS: S3 answers 503 in stage 0: it says so, tries again, and installs when S3 answers"
    # S3 answers 503 in stage 1 for longer than the limit: it hands over to stage 0. Stage 0 finds S3
    # answering, and boots stage 1 again.
    touch "$s3/instances/$id/S3-IS-DOWN"
    boot
    rebooted "$stage1" "StatusCode: 503" "$unreachable" "not reachable for 20 seconds" "handing over to stage 0: rebooting"
    [ -z "$(flag)" ] || fail "the flag has a reason: $(flag)"
    echo "PASS: S3 answers 503 in stage 1 for longer than the limit: it hands over to stage 0"
    # Still down: stage 0 reboots after the limit and keeps the flag, so stage 0 runs again.
    boot
    rebooted "$stage0" "StatusCode: 503" "$unreachable" "not reachable for 20 seconds" "rebooting. /stage0.true stays"
    on_disk0 stage0.true || fail "the flag is gone"
    rm "$s3/instances/$id/S3-IS-DOWN"
    boot
    rebooted "$stage0" "nothing is pending in S3: rebooting into stage 1"
    refuse "FAILED"
    echo "PASS: S3 answers 503 in stage 0 for longer than the limit: it reboots into stage 0, and boots stage 1 once S3 answers"
    # The registry cannot be reached during an install: the same. Nothing listens on port 9.
    printf 'STAGE1_IMAGE=10.0.2.2:9/nothing\nSTAGE2_IMAGE=10.0.2.2:9/nothing\n' > "$s3/instances/$id/definition.env"
    touch "$s3/instances/$id/install"
    hands_over "install is in S3"
    boot
    rebooted "$stage0" "writing the stage 1 files of 10.0.2.2:9/nothing" "connection refused" "$unreachable" \
      "writing the stage 1 files of 10.0.2.2:9/nothing" "not reachable for 20 seconds" "rebooting. /stage0.true stays"
    refuse "FAILED"
    [ -e "$s3/instances/$id/install" ] && on_disk0 stage0.true || fail "install or the flag is gone"
    echo "PASS: the registry cannot be reached during an install: stage 0 tries again, then reboots into stage 0; install stays in S3"
    ;;
esac
