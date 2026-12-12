# Runs the deeplo binary built on the host as a plain process.
FROM debian:trixie-slim

RUN apt-get update \
 && apt-get install -y --no-install-recommends git openssh-client ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && useradd -u 1000 -m deeplo \
 && install -d -o deeplo -g deeplo /var/lib/deeplo /run/deeplo /etc/deeplo

ENV PATH=/opt/deeplo/bin:$PATH

COPY entrypoint.sh /usr/local/sbin/entrypoint.sh

ENTRYPOINT ["/usr/local/sbin/entrypoint.sh"]
