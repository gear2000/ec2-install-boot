#!/bin/bash
# Runs when ec2-install-boot-switch-root.target has stopped the memory OS. Disk 1 is on /mnt/target.
set -euo pipefail
say() { echo "ec2-install-boot: $*" >&2; }

# A service with KillMode=process, such as the SSM agent, leaves processes when it stops. Every
# process that is left goes, except PID 1, kernel threads, this script and the journal. PID 1
# stops the journal at the switch, and the OS on disk 1 starts its own.
for dir in /proc/[0-9]*; do
  pid=${dir#/proc/}
  if [ "$pid" = 1 ] || [ "$pid" = $$ ]; then continue; fi
  # A kernel thread has no command line. A process that is gone has no files.
  cmd=$(tr '\0' ' ' 2>/dev/null < "$dir/cmdline") || continue
  comm=$(cat 2>/dev/null < "$dir/comm") || continue
  if [ -z "$cmd" ] || [ "$comm" = systemd-journal ]; then continue; fi
  if kill -KILL "$pid" 2>/dev/null; then say "killed $pid, left by a service that stopped: $cmd"; fi
done

# The memory OS configured the network. Its addresses would live on with nobody to renew the
# lease, and NetworkManager would take them as made by someone else. The OS on disk 1 starts
# from a link that is down and has no address.
for link in /sys/class/net/*; do
  link=${link##*/}
  [ "$link" != lo ] || continue
  ip link set "$link" down
  ip address flush dev "$link"
done
rm -rf /run/systemd/netif
udevadm info --cleanup-db

say "switching root to the OS on disk 1"
exec systemctl --no-block switch-root /mnt/target
