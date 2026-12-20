#!/bin/sh
set -e
key=/etc/ssh/hostkeys/ssh_host_ed25519_key
[ -f "$key" ] || ssh-keygen -q -t ed25519 -N "" -f "$key"
exec /opt/deeplo-dev/bin/forge
