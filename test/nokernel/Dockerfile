# A stage 2 without a kernel, for TRANSITION=switchroot: Ubuntu with systemd, udev, networkd, resolved,
# timesyncd and the probe, and no /boot or /lib/modules. Stage 1 copies its modules to it.
# It has a script in the directory of STAGE2_SCRIPTS, which an install must remove.
# Built with test/ as the context.
FROM ubuntu:26.04
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      systemd systemd-sysv systemd-resolved systemd-timesyncd udev kmod iproute2 procps \
 && rm -rf /var/lib/apt/lists/* \
 && ! ls /boot/vmlinuz* /lib/modules/* > /dev/null 2>&1
COPY nokernel/10-dhcp.network /etc/systemd/network/
COPY nokernel/resolv.conf /etc/tmpfiles.d/
COPY probe/probe.service /etc/systemd/system/
COPY probe/probe /usr/local/sbin/
RUN systemctl enable systemd-networkd systemd-resolved systemd-timesyncd probe \
 && : > /etc/machine-id \
 && mkdir -p /etc/ec2-install-boot/stage2.d \
 && touch /etc/ec2-install-boot/stage2.d/00-of-the-image.sh
