# Stage 1, sourced by boot.sh: a small memory OS of the target system, with the kernel of stage 2.
# GRUB boots it while /stage0.true is missing on disk 0. It reads S3 and does one of two things:
#   hold                  hand over to stage 0
#   else local            boot stage 2. install is left in S3
#   else install          hand over to stage 0
#   else                  boot stage 2
# To hand over, it creates /stage0.true on disk 0 and reboots. Whatever it cannot do itself, such
# as booting a disk 1 without an OS, also hands over, with the reason in the flag: stage 0 then
# stays once and says why. Stage 2 is booted by switch root, or by kexec with TRANSITION=kexec.

give_up() {
  hand_over ""
}

# Any other failure hands over with the last thing said as the reason.
on_exit() {
  local rc=$?
  [ $rc = 0 ] || [ $rc = 75 ] || hand_over "${reason:-the stage 1 script failed with status $rc}"
}
die() {
  reason="$*"
  say "$reason"
  exit 1
}

# hand_over <reason>: create /stage0.true on disk 0, with the reason stage 1 could not boot stage 2
# if there is one, and reboot. disk 0 is unmounted before the reboot, so the flag is on the disk
# when GRUB reads it.
hand_over() {
  trap - EXIT
  umount -q $root 2> /dev/null || true
  mkdir -p $disk0
  if mount LABEL=BOOT_CTRL $disk0 && printf '%s' "$1" > $disk0/stage0.true && umount $disk0; then
    say "handing over to stage 0${1:+ because $1}: rebooting"
    systemctl reboot
  else
    say "cannot create /stage0.true on disk 0: staying in stage 1"
  fi
  exit 0
}

# add_modules: when stage 2 has no modules for the kernel of stage 1, they are copied to disk 1,
# so that it can load drivers. For a stage 2 with the same kernel as stage 1 this does nothing.
# The copy gets its name only when it is complete.
add_modules() {
  local version dir
  version=$(uname -r)
  dir=$root$(in_root /lib/modules)
  [ ! -d "$dir/$version" ] || return 0
  mount -o remount,rw $root
  mkdir -p "$dir"
  rm -rf "$dir/.$version.part"
  cp -a "/lib/modules/$version" "$dir/.$version.part"
  mv "$dir/.$version.part" "$dir/$version"
  mount -o remount,ro $root
  say "copied the modules of the kernel $version to disk 1"
}

# switch_root: disk 1 is mounted on $root. PID 1 switches root only when it runs in an initrd,
# which it reads from /etc/initrd-release when it starts. Only then does it delete the files of
# stage 1 from RAM after the switch. So the file is made, and PID 1 runs itself again.
# ec2-install-boot-switch-root.target then stops stage 1 and switches.
switch_root() {
  cp /etc/os-release /etc/initrd-release
  systemctl daemon-reexec
  for _ in $(seq 30); do
    systemctl show -p Version --value > /dev/null 2>&1 && break
    sleep 1
  done
  # Disk 1 stays mounted: it becomes /. A failure of the switch hands over to stage 0.
  trap - EXIT
  systemctl --no-block isolate ec2-install-boot-switch-root.target
}

boot_stage2() {  # boot_stage2 <why>
  local disk kernel initrd transition
  transition=$(value TRANSITION)
  udevadm settle
  disk=$(blkid -L TARGET_ROOT) || die "disk 1 has no OS: no disk has the label TARGET_ROOT"
  mkdir -p $root
  # Read-only: stage 2 checks its root filesystem and mounts it read-write, as at any boot.
  mount -o ro "$disk" $root
  [ -e $root/etc/ec2-install-boot.installed ] || die "disk 1 has no complete install: $disk has no /etc/ec2-install-boot.installed"
  check_init "the OS on disk 1"
  say "$1: booting stage 2, $(cat $root/etc/ec2-install-boot.installed), by $transition"
  if [ "$transition" = kexec ]; then
    read -r kernel initrd < <(find_kernel) ||
      die "stage 2 cannot be booted by kexec: /boot has no vmlinuz-<version> with an initrd of the same version"
    kexec -l "$kernel" --initrd="$initrd" --command-line="root=LABEL=TARGET_ROOT ro console=ttyS0 selinux=0"
    umount $root
    trap - EXIT
    systemctl kexec
    return
  fi
  add_modules
  switch_root
}

main() {
  trap on_exit EXIT
  state=$(ec2-install-boot self show)
  if [ "$(value HOLD)" = yes ]; then
    say "hold is in S3"
    hand_over ""
  elif [ "$(value LOCAL)" = yes ] && [ "$(value INSTALL)" = yes ]; then
    boot_stage2 "local is in S3, install is left there"
  elif [ "$(value LOCAL)" = yes ]; then
    boot_stage2 "local is in S3"
  elif [ "$(value INSTALL)" = yes ]; then
    say "install is in S3"
    hand_over ""
  else
    boot_stage2 "nothing is pending in S3"
  fi
}
