# Stage 0, sourced by boot.sh: the memory OS that holds all the logic. GRUB boots it while
# /stage0.true exists on disk 0. It reads S3, in this order:
#   hold      stay, touch no disk, keep the flag
#   script    the one that STAGE0_SCRIPT names runs first, once in a boot. If it fails: stay
#   install   (and no local) write stage 1 to disk 0 and stage 2 to disk 1, delete install,
#             remove the flag, reboot into stage 1
#   else      disk 0 has stage 1: remove the flag and reboot into stage 1. Else stay.
# Every failure stays in stage 0, with the flag, and says why on the serial console and in
# instances/<id>/report in S3.

# report runs|stays|left: write the report, for "instance show". It never stops stage 0.
report() {
  ec2-install-boot self report "$1" || say "cannot write the report to S3, going on"
}

give_up() {
  say "rebooting. /stage0.true stays, so stage 0 runs again"
  systemctl reboot
}

# A run that ends with 75 leaves nothing mounted, so that the next run can mount again. Any other end
# means that stage 0 stays: leave takes this trap away before it reboots.
on_exit() {
  local rc=$?
  umount -q $root $disk0 2>/dev/null || true
  [ $rc != 75 ] || return 0
  [ $rc = 0 ] || say "FAILED, staying in stage 0. The reason is above."
  report stays
}

# leave <why>: reboot into stage 1. The flag is gone, and no disk is mounted.
leave() {
  trap - EXIT
  say "$1: rebooting into stage 1"
  report left
  systemctl reboot
  exit 0
}

# run_script <name>: run scripts/<name> from S3 as root, once in a boot, also when this file runs
# again. A script that reboots the machine takes over: nothing may be written after that.
run_script() {
  local file=/run/ec2-install-boot.script
  [ ! -e $file.done ] || return 0
  say "running scripts/$1"
  ec2-install-boot self get "scripts/$1" > $file
  chmod 700 $file
  $file || die "scripts/$1 ended with status $?"
  if [ "$(systemctl is-system-running)" = stopping ]; then
    trap - EXIT
    say "scripts/$1 reboots the machine"
    exit 0
  fi
  touch $file.done
  say "scripts/$1 is done"
}

# unpack <image> <what> <dir> [file]...: the files of the image, or only the files named, into dir.
# Nothing passes through RAM or /tmp: the stream goes from the registry to tar to the disk.
unpack() {
  local image=$1 what=$2 dir=$3 status
  shift 3
  ec2-install-boot export "$image" |
    tar -x -p --numeric-owner --xattrs --xattrs-include='*' -C "$dir" "$@" && return
  status=("${PIPESTATUS[@]}")
  # The status of export, 75 when the registry cannot be reached, wins over that of tar.
  [ "${status[0]}" = 0 ] || exit "${status[0]}"
  if [ "$(stat -f -c %a "$dir")" = 0 ] || [ "$(stat -f -c %d "$dir")" = 0 ]; then
    die "$what is too small for $image: $(df -h --output=size "$dir" | tail -n 1 | tr -d ' ') is full"
  fi
  die "cannot unpack $image onto $what"
}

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

# write_stage1 <image>: the stage 1 kernel and initramfs go to disk 0 beside the old ones, are
# synced and checked against stage1.sha256 as read back from the disk, and only then renamed.
# stage1-vmlinuz is renamed last: stage 0 counts stage 1 as there when it exists. The flag stays
# set until both stages are installed, so a cut-off write leaves a disk 0 that boots stage 0.
write_stage1() {
  local new=$disk0/stage1.new
  say "writing the stage 1 files of $1 to disk 0"
  rm -rf $new
  mkdir $new
  unpack "$1" "disk 0" $new stage1-vmlinuz stage1-initrd.img stage1.sha256
  sync -f $disk0
  echo 1 > /proc/sys/vm/drop_caches
  (cd $new && sha256sum --quiet -c stage1.sha256) || die "the stage 1 files of $1 on disk 0 do not match stage1.sha256"
  rm -f $disk0/stage1-vmlinuz
  mv $new/stage1-initrd.img $disk0/stage1-initrd.img
  mv $new/stage1-vmlinuz $disk0/stage1-vmlinuz
  rm -rf $new
  sync -f $disk0
  say "wrote the stage 1 files of $1 to disk 0:$(du -h $disk0/stage1-* | awk '{printf " %s %s", $2, $1}')"
}

install_os() {  # install_os <image> <disk> <transition>
  local image=$1 disk=$2 transition=$3 data
  say "installing $image on $disk"
  wipefs -qa "$disk"
  # The two ext4 features are left out so that older target systems can check and mount the disk.
  mkfs.ext4 -qF -L TARGET_ROOT -O ^orphan_file,^metadata_csum_seed "$disk"
  mkdir -p $root
  mount "$disk" $root
  unpack "$image" "disk 1 ($disk)" $root
  check_init "$image"
  if [ "$transition" = kexec ] && ! find_kernel > /dev/null; then
    die "$image cannot be booted by kexec: /boot has no vmlinuz-<version> with an initrd of the same version"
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
  # Written last: stage 1 boots stage 2 only from a disk 1 that has it.
  echo "$image" > $root/etc/ec2-install-boot.installed
  sync -f $root
  umount $root
  say "installed $image on $disk"
}

install() {
  local stage1_image stage2_image disk rc=0
  [ -z "$(value PROBLEM)" ] || die "install is in S3, but there is $(value PROBLEM). Nothing was written"
  stage1_image=$(value STAGE1_IMAGE) stage2_image=$(value STAGE2_IMAGE)
  # Everything that can say no comes before the first write, so that a mistake in a name or a full
  # pull limit leaves the machine with the system it has.
  say "looking up $stage1_image and $stage2_image"
  ec2-install-boot lookup "$stage1_image" "$stage2_image" || rc=$?
  if [ $rc != 0 ]; then
    say "nothing was written"
    exit $rc
  fi
  disk=$(find_disk1)
  mkdir -p $disk0
  mount LABEL=BOOT_CTRL $disk0
  write_stage1 "$stage1_image"
  install_os "$stage2_image" "$disk" "$(value TRANSITION)"
  ec2-install-boot self delete "instances/$(value INSTANCE_ID)/install"
  say "deleted install in S3"
  rm $disk0/stage0.true
  umount $disk0
  leave "both stages are installed"
}

main() {
  trap on_exit EXIT
  state=$(ec2-install-boot self show)
  report runs

  # hold wins over everything else in S3, and no disk is touched: not even disk 0 is mounted.
  if [ "$(value HOLD)" = yes ]; then
    say "hold is in S3: staying in stage 0. No disk is touched, and every other file in S3 is left as it is"
    exit 0
  fi
  [ -z "$(value STAGE0_SCRIPT)" ] || run_script "$(value STAGE0_SCRIPT)"
  if [ "$(value INSTALL)" = yes ] && [ "$(value LOCAL)" = no ]; then
    install
  fi

  local why="nothing is pending in S3"
  if [ "$(value LOCAL)" = yes ]; then why="local is in S3"; fi
  if [ "$(value INSTALL)" = yes ]; then why+=", install is left there and ignored"; fi
  mkdir -p $disk0
  mount LABEL=BOOT_CTRL $disk0
  if ! [ -e $disk0/stage1-vmlinuz ]; then
    umount $disk0
    say "$why, and disk 0 has no stage 1: staying in stage 0. Put install in S3 to install both stages"
    exit 0
  fi
  # Stage 1 writes into the flag why it could not boot stage 2. Stage 0 then stays once.
  local reason
  reason=$(cat $disk0/stage0.true)
  if [ -n "$reason" ]; then
    : > $disk0/stage0.true
    umount $disk0
    say "stage 1 could not boot stage 2: $reason"
    say "staying in stage 0. A reboot tries stage 1 again, and install in S3 installs both stages again"
    exit 0
  fi
  rm $disk0/stage0.true
  umount $disk0
  leave "$why"
}
