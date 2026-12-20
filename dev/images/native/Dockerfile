# Native mode: a systemd machine where dev/dev installs deeplo with scripts/install.sh.
# The admin user runs the installer through sudo, like on a real server.
FROM deeplo-dev-machine

RUN apt-get update \
 && apt-get install -y --no-install-recommends git \
 && rm -rf /var/lib/apt/lists/* \
 && useradd -m -s /bin/bash admin \
 && echo 'admin ALL=(ALL) NOPASSWD: ALL' >/etc/sudoers.d/admin
