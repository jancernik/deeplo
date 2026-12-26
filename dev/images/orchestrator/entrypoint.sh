#!/bin/sh
# Secrets come from the host with its file ownership, so they are copied for the deeplo user.
set -e
install -o deeplo -g deeplo -m 600 /state/secrets/* /etc/deeplo/
exec setpriv --reuid deeplo --regid deeplo --init-groups deeplo daemon
