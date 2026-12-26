# Git over SSH for the sample repos. The forge binary from dev/forge runs sshd and
# sends the push webhooks.
FROM debian:trixie-slim

RUN apt-get update \
 && apt-get install -y --no-install-recommends openssh-server git \
 && rm -rf /var/lib/apt/lists/* /etc/ssh/ssh_host_* \
 && useradd -m -d /srv/git -s /usr/bin/git-shell git \
 && mkdir -p /run/sshd /etc/ssh/hostkeys

COPY sshd.conf /etc/ssh/sshd_config.d/forge.conf
COPY entrypoint.sh /usr/local/sbin/entrypoint.sh

ENTRYPOINT ["/usr/local/sbin/entrypoint.sh"]
