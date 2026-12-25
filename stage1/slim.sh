#!/bin/sh
# Turns a boot image (Ubuntu or Rocky Linux) into stage 1: a system that runs from RAM, starts
# ec2-install-boot, and has no SSM agent, no sudo and no package manager. The kernel and its
# modules stay as they are, so stage 1 and the boot image as stage 2 run the same kernel.
set -eux
version=$(ls /lib/modules)

# GRUB loads the initramfs, which is compressed with zstd.
grep -qsx CONFIG_RD_ZSTD=y "/boot/config-$version" "/lib/modules/$version/config"

# kexec for TRANSITION=kexec, ip for the hand over of the network at the switch root.
if command -v dnf > /dev/null; then
  dnf install -y --setopt=install_weak_deps=False kexec-tools iproute
  rpm -e amazon-ssm-agent sudo
  # kexec-tools brings kdump, which needs memory set aside at boot.
  systemctl disable kdump
  # The package manager and what only it, dracut or a login needs. --nodeps: the database goes too.
  rpm -qa --qf '%{NAME}\n' | grep -E '^(python3.*|dnf.*|libdnf.*|yum|rpm.*|binutils.*|dracut.*|cracklib-dicts)$' |
    xargs rpm -e --nodeps
  rm -rf /usr/lib/sysimage/rpm /var/lib/rpm /var/lib/dnf /var/cache/dnf /var/log/dnf*
else
  apt-get update
  apt-get install -y --no-install-recommends kexec-tools iproute2
  SUDO_FORCE_REMOVE=yes apt-get purge -y --autoremove amazon-ssm-agent sudo initramfs-tools initramfs-tools-core
  # ponytail: dpkg and apt stay. Their files are small next to the kernel modules.
  rm -rf /var/lib/apt/lists/* /var/cache/apt/*
fi

# What a system in RAM that lives for seconds does not need: a second copy of the kernel, its
# symbols, firmware, the hardware database of udev, and documentation.
rm -rf "/lib/modules/$version/vmlinuz" "/lib/modules/$version/System.map" /boot/initr* /usr/lib/firmware \
  /etc/udev/hwdb.bin /usr/lib/udev/hwdb.bin /usr/lib/udev/hwdb.d \
  /usr/share/doc /usr/share/man /usr/share/info /usr/share/locale /usr/share/python3-wheels
# Only the modules stage 1 needs, and those they need: the disks (nvme, ext4) and the network on
# EC2 (ena) and in QEMU (virtio). The OS on disk 1 has its own modules.
# ponytail: a stage 2 without modules for this kernel gets a copy of only these.
# The output goes to a file first, so that set -e stops the build when modprobe fails.
modprobe -S "$version" --show-depends -a nvme ext4 ena virtio_net virtio_pci > /tmp/depends
awk '$1 == "insmod" {print $2}' /tmp/depends > /tmp/keep
find "/lib/modules/$version" -name '*.ko*' | grep -vxF -f /tmp/keep | xargs rm -f
rm /tmp/depends /tmp/keep
depmod "$version"

# Stage 1 runs no scripts: this is what runs those of STAGE2_SCRIPTS in the boot image.
rm -f /etc/systemd/system/stage2-scripts.service /etc/systemd/system/multi-user.target.wants/stage2-scripts.service \
  /usr/local/sbin/stage2-scripts

# The kernel runs /init from the initramfs. ec2-install-boot.service runs boot.sh.
ln -s usr/lib/systemd/systemd /init
systemctl enable ec2-install-boot
find /lib/modules -name "*.ko*" | wc -l
du -sxh /
