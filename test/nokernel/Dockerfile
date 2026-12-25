# An OS without a kernel, for TRANSITION=switchroot: Ubuntu with systemd and the probe, and no
# /boot or /lib/modules. Built with test/ as the context.
FROM ubuntu:26.04
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv kmod iproute2 \
 && rm -rf /var/lib/apt/lists/* \
 && ! ls /boot/vmlinuz* /lib/modules/* > /dev/null 2>&1
COPY probe/probe.service /etc/systemd/system/
COPY probe/probe /usr/local/sbin/
RUN systemctl enable probe \
 && : > /etc/machine-id
