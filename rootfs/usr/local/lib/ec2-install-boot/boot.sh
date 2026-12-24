#!/bin/bash
# Runs once at each boot of the memory OS. An rc.local in S3 runs in place of everything below it.
set -euo pipefail
shopt -s inherit_errexit

say() { echo "ec2-install-boot: $*" >&2; }
die() { say "$*"; exit 1; }
trap '[ $? = 0 ] || say "FAILED, staying in the memory OS. The reason is above."' EXIT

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
disk0=/mnt/disk0 root=/mnt/target
mkdir -p $disk0 $root
mount LABEL=BOOT_CTRL $disk0

# ponytail: disk 1 is the NVMe disk besides disk 0 (label BOOT_CTRL) that has the label TARGET_ROOT.
# If no disk has it, disk 1 is the only other NVMe disk. With more disks it is the one with the first
# EBS device name (sdb before sdc), which EBS keeps in the NVMe identify data. Instance store is
# skipped. Limits: a data disk attached without a disk 1 is taken for disk 1, and two-letter names
# (xvdba) sort before xvdc.
find_disk1() {
  local boot others labelled disk name names=""
  udevadm settle
  boot=$(lsblk -npo PKNAME "$(blkid -L BOOT_CTRL)")
  [ -n "$boot" ] || die "cannot find the disk of the BOOT_CTRL partition"
  others=$(lsblk -dnpo NAME,TYPE,MODEL |
    awk -v boot="$boot" '$1 ~ /nvme/ && $2 == "disk" && $1 != boot && !/NVMe Instance Storage/ {print $1}')
  [ -n "$others" ] || die "there is no disk 1"
  # shellcheck disable=SC2086
  labelled=$(lsblk -dnpo NAME,LABEL $others | awk '$2 == "TARGET_ROOT" {print $1}')
  if [ -n "$labelled" ]; then
    [ "$(wc -l <<< "$labelled")" = 1 ] || die "more than one disk has the label TARGET_ROOT: ${labelled//$'\n'/ }"
    echo "$labelled"
    return
  fi
  if [ "$(wc -l <<< "$others")" = 1 ]; then
    echo "$others"
    return
  fi
  for disk in $others; do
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
  ec2-install-boot export "$image" |
    tar -x -p --numeric-owner --xattrs --xattrs-include='*' -C $root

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
