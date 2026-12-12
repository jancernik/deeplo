# Debian with systemd as PID 1 and OpenSSH, the base of every dev machine.
FROM debian:trixie

ENV container=docker

# The masked units would touch the host kernel or its devices.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      systemd systemd-sysv dbus openssh-server ca-certificates curl sudo \
 && rm -rf /var/lib/apt/lists/* /etc/ssh/ssh_host_* \
 && mkdir /etc/ssh/hostkeys \
 && systemctl mask \
      getty.target console-getty.service systemd-logind.service \
      systemd-udevd.service systemd-udevd-kernel.socket systemd-udevd-control.socket \
      systemd-modules-load.service systemd-sysctl.service systemd-binfmt.service \
      proc-sys-fs-binfmt_misc.automount systemd-firstboot.service systemd-remount-fs.service \
      sys-kernel-debug.mount sys-kernel-tracing.mount

COPY sshd.conf /etc/ssh/sshd_config.d/dev.conf
COPY hostkey.service /etc/systemd/system/hostkey.service
COPY entrypoint.sh /usr/local/sbin/entrypoint.sh
RUN systemctl enable hostkey.service ssh.service

STOPSIGNAL SIGRTMIN+3
ENTRYPOINT ["/usr/local/sbin/entrypoint.sh"]
