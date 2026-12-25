#!/bin/bash
# Runs once at each boot of the memory OS. An rc.local in S3 runs in place of everything below the loop.
set -euo pipefail
shopt -s inherit_errexit

say() { echo "ec2-install-boot: $*" >&2; }
die() { say "$*"; exit 1; }
disk0=/mnt/disk0 root=/mnt/target

# ec2-install-boot exits with 75 when the metadata service, S3 or a registry cannot be reached.
# The loop then runs the script again from the start, and after 5 minutes of that it reboots.
# Each run is a new process, so that errexit holds in it.
if [ "${1:-}" != --once ]; then
  limit=${EC2_INSTALL_BOOT_RETRY_SECONDS:-300} since=
  while :; do
    rc=0
    "$0" --once || rc=$?
    [ "$rc" = 75 ] || exit "$rc"
    since=${since:-$SECONDS}
    if [ $((SECONDS - since)) -ge "$limit" ]; then
      say "the metadata service, S3 or the registry was not reachable for $limit seconds: rebooting"
      systemctl reboot
      exit 0
    fi
    say "cannot reach the metadata service, S3 or the registry: trying again in 10 seconds"
    sleep 10
  done
fi
# A run that ends with 75 leaves nothing mounted, so that the next run can mount again.
trap 'rc=$?; umount -q $root $disk0 2>/dev/null || true
  [ $rc = 0 ] || [ $rc = 75 ] || say "FAILED, staying in the memory OS. The reason is above."' EXIT

state=$(ec2-install-boot self show)
value() { sed -n "s/^$1=//p" <<< "$state"; }

# hold wins over everything else in S3, and no disk is touched: not even disk 0 is mounted.
if [ "$(value HOLD)" = yes ]; then
  say "hold is in S3: staying in the memory OS. No disk is touched, and every other file in S3 is left as it is"
  exit 0
fi

rc_local=$(value RC_LOCAL)
if [ -n "$rc_local" ]; then
  say "running $rc_local in place of the baked script"
  ec2-install-boot self get "$rc_local" > /run/ec2-install-boot.rc.local
  chmod 700 /run/ec2-install-boot.rc.local
  exec /run/ec2-install-boot.rc.local
fi

say "running the baked script"
cmdline='root=LABEL=TARGET_ROOT ro console=ttyS0 selinux=0'
mkdir -p $disk0 $root
mount LABEL=BOOT_CTRL $disk0

# ponytail: disk 1 is the NVMe disk besides disk 0 (label BOOT_CTRL) that has the label TARGET_ROOT.
# If no disk has it, disk 1 is a blank disk: no filesystem and no partition table on the whole disk.
# A disk with anything on it and without the label is never wiped. With more blank disks it is the
# one with the first EBS device name (sdb before sdc), which EBS keeps in the NVMe identify data.
# Instance store is skipped. Limit: two-letter names (xvdba) sort before xvdc.
find_disk1() {
  local boot others disk signatures labelled="" blank="" used="" name names=""
  udevadm settle
  boot=$(lsblk -npo PKNAME "$(blkid -L BOOT_CTRL)")
  [ -n "$boot" ] || die "cannot find the disk of the BOOT_CTRL partition"
  others=$(lsblk -dnpo NAME,TYPE,MODEL |
    awk -v boot="$boot" '$1 ~ /nvme/ && $2 == "disk" && $1 != boot && !/NVMe Instance Storage/ {print $1}')
  [ -n "$others" ] || die "there is no disk 1"
  for disk in $others; do
    # Read from the disk, not from udev: udev can miss the mkfs of a try that failed a moment ago.
    # A plain assignment, so that a failing wipefs stops the script instead of reading as blank.
    signatures=$(wipefs -n -i -O TYPE,LABEL "$disk")
    if awk '$2 == "TARGET_ROOT" {found = 1} END {exit !found}' <<< "$signatures"; then
      labelled+=" $disk"
    elif [ -z "$signatures" ]; then
      blank+=" $disk"
    else
      used+=" $disk"
    fi
  done
  if [ -n "$labelled" ]; then
    [ "$(wc -w <<< "$labelled")" = 1 ] || die "more than one disk has the label TARGET_ROOT:$labelled"
    echo "${labelled# }"
    return
  fi
  [ -n "$blank" ] || die "no disk to install on: ${used# } has data and not the label TARGET_ROOT." \
    "It is never wiped. To install on it, wipe it (wipefs -a) or give it the label TARGET_ROOT."
  if [ "$(wc -w <<< "$blank")" = 1 ]; then
    echo "${blank# }"
    return
  fi
  for disk in $blank; do
    nvme id-ctrl --raw-binary "$disk" > /run/nvme-id
    name=$(dd if=/run/nvme-id bs=1 skip=3072 count=32 status=none | tr -d ' \0' | sed -E 's|^/dev/||; s/^(sd|xvd)//')
    [ -n "$name" ] || die "cannot tell which disk is disk 1: $disk has no EBS device name"
    names+="$name $disk"$'\n'
  done
  sort <<< "${names%$'\n'}" | sed -n '1s/.* //p'
}

# in_root <path>: the path on disk 1, with each link followed inside disk 1. An absolute link means
# the root of disk 1, never that of the memory OS.
in_root() {
  local rest=${1#/} path="" part link hops=0
  while [ -n "$rest" ]; do
    part=${rest%%/*}
    if [ "$part" = "$rest" ]; then rest=; else rest=${rest#*/}; fi
    case $part in
      ''|.) ;;
      ..) path=${path%/*} ;;
      *)
        if [ -L "$root$path/$part" ]; then
          [ $((hops += 1)) -le 40 ] || return 1
          link=$(readlink "$root$path/$part")
          [[ $link = /* ]] || link=$path/$link
          rest=${link#/}${rest:+/$rest} path=
        else
          path+=/$part
        fi ;;
    esac
  done
  echo "${path:-/}"
}

# check_init <what>: switchroot hands PID 1 over to the systemd on disk 1. It must be there.
check_init() {
  local init p
  for init in /sbin/init /usr/lib/systemd/systemd; do
    p=$(in_root $init) && [ -f "$root$p" ] && [ -x "$root$p" ] ||
      die "$1 has no init: $init is missing on disk 1. switchroot needs /sbin/init and /usr/lib/systemd/systemd"
  done
}

# add_modules: the OS on disk 1 runs on the kernel of the memory OS, so it needs the modules of that
# kernel to load drivers. They are copied when disk 1 has none for this kernel, and nothing else of
# the kernel files on disk 1 is touched. The copy gets its name only when it is complete.
add_modules() {
  local version dir
  version=$(uname -r)
  dir=$root$(in_root /lib/modules)
  if [ -d "$dir/$version" ]; then
    say "disk 1 has the modules of the kernel $version"
    return
  fi
  mkdir -p "$dir"
  rm -rf "$dir/.$version.part"
  cp -a "/lib/modules/$version" "$dir/.$version.part"
  mv "$dir/.$version.part" "$dir/$version"
  say "copied the modules of the kernel $version to disk 1"
}

install_os() {  # install_os <image> <transition>: leaves disk 1 mounted for switchroot
  local image=$1 transition=$2 disk k i v kernel="" initrd=""
  disk=$(find_disk1)
  say "installing $image on $disk"
  # Without target-installed, a half installed disk 1 is never booted.
  rm -f $disk0/target-installed $disk0/target-vmlinuz $disk0/target-initrd.img
  sync -f $disk0
  wipefs -qa "$disk"
  # The two ext4 features are left out so that older target systems can check and mount the disk.
  mkfs.ext4 -qF -L TARGET_ROOT -O ^orphan_file,^metadata_csum_seed "$disk"
  mount "$disk" $root
  # pipefail gives the status of tar. The status of export, 75 when the registry cannot be reached, wins.
  ec2-install-boot export "$image" |
    tar -x -p --numeric-owner --xattrs --xattrs-include='*' -C $root ||
    exit $((PIPESTATUS[0] ? PIPESTATUS[0] : PIPESTATUS[1]))

  if [ "$transition" = switchroot ]; then
    # No kernel is needed: the OS runs on the kernel of the memory OS.
    check_init "$image"
    add_modules
  else
    # The newest kernel that has an initrd: Debian and Ubuntu names, then Red Hat names.
    for k in $(printf '%s\n' $root/boot/vmlinuz-* | sort -V); do
      v=${k##*/vmlinuz-}
      for i in "$root/boot/initrd.img-$v" "$root/boot/initramfs-$v.img"; do
        if [ -f "$k" ] && [ -f "$i" ]; then kernel=$k initrd=$i; fi
      done
    done
    [ -n "$kernel" ] || die "$image is not bootable: /boot has no vmlinuz-<version> with an initrd of the same version"
  fi

  # What an OCI image lacks. Docker leaves hosts and resolv.conf empty. An empty resolv.conf stops
  # systemd-resolved and NetworkManager from making their own. An empty machine-id is filled at boot.
  mkdir -p $root/{dev,etc,proc,run,sys,tmp}
  grep -qs TARGET_ROOT $root/etc/fstab || echo 'LABEL=TARGET_ROOT / ext4 defaults 0 1' >> $root/etc/fstab
  # A filesystem labelled PERSISTENT is mounted on /data. It is never formatted or changed here.
  if data=$(blkid -L PERSISTENT); then
    grep -qs PERSISTENT $root/etc/fstab ||
      echo "LABEL=PERSISTENT /data $(blkid -o value -s TYPE "$data") defaults,nofail 0 2" >> $root/etc/fstab
    mkdir -p $root/data
    say "the filesystem labelled PERSISTENT on $data will be mounted on /data"
  fi
  value INSTANCE_ID > $root/etc/hostname
  [ -s $root/etc/hosts ] || echo '127.0.0.1 localhost' > $root/etc/hosts
  [ -L $root/etc/resolv.conf ] || [ -s $root/etc/resolv.conf ] || rm -f $root/etc/resolv.conf
  : > $root/etc/machine-id
  sync -f $root

  if [ -n "$kernel" ]; then
    cp "$initrd" $disk0/target-initrd.img
    cp "$kernel" $disk0/target-vmlinuz
    sync -f $disk0
  fi
  : > $disk0/target-installed
  sync -f $disk0
  [ "$transition" = switchroot ] || umount $root
  if [ -n "$kernel" ]; then
    say "installed $image with the kernel ${kernel##*/}"
  else
    say "installed $image, to run on the kernel $(uname -r) of the memory OS"
  fi
}

# switch_root: disk 1 is mounted on $root. PID 1 switches root only when it runs in an initrd,
# which it reads from /etc/initrd-release when it starts. Only then does it delete the files of the
# memory OS from RAM after the switch. So the file is made, and PID 1 runs itself again.
# ec2-install-boot-switch-root.target then stops the memory OS and switches.
switch_root() {
  umount $disk0
  cp /etc/os-release /etc/initrd-release
  systemctl daemon-reexec
  for _ in $(seq 30); do
    systemctl show -p Version --value > /dev/null 2>&1 && break
    sleep 1
  done
  # Disk 1 stays mounted: it becomes /.
  trap - EXIT
  systemctl --no-block isolate ec2-install-boot-switch-root.target
}

# Every boot of disk 1 without an install goes by switchroot, whatever TRANSITION says.
local_boot() {  # local_boot <why>
  local disk
  udevadm settle
  if ! [ -f $disk0/target-installed ] || ! disk=$(blkid -L TARGET_ROOT); then
    umount $disk0
    say "$1 and disk 1 has no OS: staying in the memory OS"
    exit 0
  fi
  say "$1 and disk 1 has an OS: booting it by switchroot"
  mount "$disk" $root
  check_init "the OS on disk 1"
  add_modules
  switch_root
}

if [ "$(value LOCAL)" = yes ]; then
  if [ "$(value INSTALL)" = pending ]; then
    local_boot "local is in S3, install is left there and ignored,"
  else
    local_boot "local is in S3"
  fi
elif [ "$(value INSTALL)" != pending ]; then
  local_boot "no install is pending"
else
  [ -n "$(value IMAGE)" ] || die "$(value PROBLEM)"
  transition=$(value TRANSITION)
  install_os "$(value IMAGE)" "$transition"
  ec2-install-boot self delete "instances/$(value INSTANCE_ID)/install"
  say "booting the OS on disk 1 by $transition"
  case $transition in
    switchroot)
      switch_root ;;
    reboot)
      rm $disk0/memory-os.true
      umount $disk0
      systemctl reboot ;;
    *)
      kexec -l $disk0/target-vmlinuz --initrd=$disk0/target-initrd.img --command-line="$cmdline"
      umount $disk0
      systemctl kexec ;;
  esac
fi
