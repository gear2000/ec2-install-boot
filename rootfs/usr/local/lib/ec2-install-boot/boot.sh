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

install_os() {  # install_os <image>
  local image=$1 disk k i v kernel="" initrd=""
  disk=$(find_disk1)
  say "installing $image on $disk"
  # Without these two files a half installed disk 1 is never booted.
  rm -f $disk0/target-vmlinuz $disk0/target-initrd.img
  sync -f $disk0
  wipefs -qa "$disk"
  # The two ext4 features are left out so that older target systems can check and mount the disk.
  mkfs.ext4 -qF -L TARGET_ROOT -O ^orphan_file,^metadata_csum_seed "$disk"
  mount "$disk" $root
  # pipefail gives the status of tar. The status of export, 75 when the registry cannot be reached, wins.
  ec2-install-boot export "$image" |
    tar -x -p --numeric-owner --xattrs --xattrs-include='*' -C $root ||
    exit $((PIPESTATUS[0] ? PIPESTATUS[0] : PIPESTATUS[1]))

  # The newest kernel that has an initrd: Debian and Ubuntu names, then Red Hat names.
  for k in $(printf '%s\n' $root/boot/vmlinuz-* | sort -V); do
    v=${k##*/vmlinuz-}
    for i in "$root/boot/initrd.img-$v" "$root/boot/initramfs-$v.img"; do
      if [ -f "$k" ] && [ -f "$i" ]; then kernel=$k initrd=$i; fi
    done
  done
  [ -n "$kernel" ] || die "$image is not bootable: /boot has no vmlinuz-<version> with an initrd of the same version"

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

  cp "$initrd" $disk0/target-initrd.img
  cp "$kernel" $disk0/target-vmlinuz
  umount $root
  sync -f $disk0
  say "installed $image with the kernel ${kernel##*/}"
}

transition=kexec
if [ "$(value INSTALL)" = pending ]; then
  [ -n "$(value IMAGE)" ] || die "$(value PROBLEM)"
  install_os "$(value IMAGE)"
  ec2-install-boot self delete "instances/$(value INSTANCE_ID)/install"
  transition=$(value TRANSITION)
elif [ -f $disk0/target-vmlinuz ] && [ -f $disk0/target-initrd.img ] && blkid -L TARGET_ROOT > /dev/null; then
  say "no install is pending and disk 1 has an OS"
else
  umount $disk0
  say "no install is pending and disk 1 has no OS: staying in the memory OS"
  exit 0
fi

say "booting the OS on disk 1 by $transition"
if [ "$transition" = reboot ]; then
  rm $disk0/memory-os.true
else
  kexec -l $disk0/target-vmlinuz --initrd=$disk0/target-initrd.img --command-line="$cmdline"
fi
umount $disk0
systemctl "$transition"
