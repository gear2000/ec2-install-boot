# The OS the test installs: an Ubuntu with a kernel, an initrd that mounts root by label, a
# service that reports from the running system, and the probe. The memory OS already has the
# kernel and systemd. Built with test/ as the context.
FROM docker.io/config0/ec2-memory-os
RUN apt-get update \
 && apt-get install -y --no-install-recommends initramfs-tools zstd \
 && update-initramfs -c -k all \
 && rm -rf /var/lib/apt/lists/*
COPY target/target-os.service probe/probe.service /etc/systemd/system/
COPY probe/probe /usr/local/sbin/
RUN systemctl enable target-os probe
