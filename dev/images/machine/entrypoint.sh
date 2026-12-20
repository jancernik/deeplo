#!/bin/sh
# Unprivileged containers get a read-only cgroup tree, and systemd needs to write to it.
mount -o remount,rw /sys/fs/cgroup 2>/dev/null || true
exec /sbin/init
