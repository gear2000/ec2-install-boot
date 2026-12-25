#!/bin/bash
# Runs once at each boot of stage 0 and of stage 1. The stage 0 image has stage0.sh beside this
# file, the stage 1 image stage1.sh: that is how the script knows where it runs. Each defines
# main, which reads S3 and acts, and give_up, which runs when the metadata service or S3 cannot
# be reached for 5 minutes.
#   usage: boot.sh                    main, run again while it ends with 75
#          boot.sh --built-in         stage 0 only, for a script of STAGE0_SCRIPTS: the same without the scripts
#          boot.sh --hand-over WHY    stage 1 only: make stage 0 run at the next boot, and reboot
set -euo pipefail
shopt -s inherit_errexit

say() { echo "ec2-install-boot: $*" >&2; }
die() { say "$*"; exit 1; }
lib=/usr/local/lib/ec2-install-boot disk0=/mnt/disk0 root=/mnt/target
if [ -e $lib/stage1.sh ]; then stage=1; else stage=0; fi
# shellcheck source=/dev/null
. $lib/stage$stage.sh

value() { sed -n "s/^$1=//p" <<< "$state"; }

# in_root <path>: the path on disk 1, with each link followed inside disk 1. An absolute link means
# the root of disk 1, never that of the running system.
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

# check_init <what>: stage 2 starts with the systemd on disk 1 as PID 1. It must be there.
check_init() {
  local init p
  for init in /sbin/init /usr/lib/systemd/systemd; do
    p=$(in_root $init) && [ -f "$root$p" ] && [ -x "$root$p" ] ||
      die "$1 has no init: $init is missing on disk 1. Stage 2 needs /sbin/init and /usr/lib/systemd/systemd"
  done
}

# find_kernel: for TRANSITION=kexec, the newest kernel in /boot of disk 1 that has an initrd, as
# "<kernel> <initrd>". Debian and Ubuntu names, then Red Hat names.
find_kernel() {
  local k i v found=""
  for k in $(printf '%s\n' $root/boot/vmlinuz-* | sort -V); do
    v=${k##*/vmlinuz-}
    for i in "$root/boot/initrd.img-$v" "$root/boot/initramfs-$v.img"; do
      if [ -f "$k" ] && [ -f "$i" ]; then found="$k $i"; fi
    done
  done
  [ -n "$found" ] && echo "$found"
}

if [ "${1:-}" = --hand-over ]; then
  hand_over "$2"
  exit
fi

# ec2-install-boot exits with 75 when the metadata service, S3 or a registry cannot be reached.
# The loop then runs the script again from the start, and after 5 minutes of that it gives up.
# Each run is a new process, so that errexit holds in it.
if [ "${1:-}" != --once ]; then
  # Go on as soon as there is a default route and a name server. network-online.target is of no use: with
  # systemd-networkd it also waits for IPv6, one to two seconds more, and with NetworkManager it can come
  # before the network card, and the first try then fails.
  for _ in $(seq 100); do
    grep -qs ^nameserver /etc/resolv.conf && grep -q $'^[^\t]*\t00000000\t' /proc/net/route && break
    sleep 0.1
  done
  limit=${EC2_INSTALL_BOOT_RETRY_SECONDS:-300} since=
  while :; do
    rc=0
    "$0" --once "$@" || rc=$?
    [ "$rc" = 75 ] || exit "$rc"
    since=${since:-$SECONDS}
    if [ $((SECONDS - since)) -ge "$limit" ]; then
      say "the metadata service, S3 or the registry was not reachable for $limit seconds"
      give_up
      exit 0
    fi
    say "cannot reach the metadata service, S3 or the registry: trying again in 10 seconds"
    sleep 10
  done
fi
main "${2:-}"
