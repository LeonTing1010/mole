# mole-server — sing-box REALITY + hysteria2 + Brutal keeper
# NOTE: TCP Brutal DKMS kernel module MUST be installed on the HOST, not in
# this container (it needs kernel headers + /proc write access). The keeper
# Python here writes /proc/net/tcp_brutal/rules — run with --privileged or
# -v /proc:/proc to let it actually apply rules.
#
# Usage:
#   docker build -t ghcr.io/leonting1010/mole-server:latest .
#   docker run -d --name mole-server --net host --privileged \
#     -e MOLE_SERVER_IP=<public-server-ip> \
#     -v /etc/mole:/etc/mole -v /proc:/proc \
#     ghcr.io/leonting1010/mole-server:latest

FROM debian:bookworm-slim AS builder

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get -qqy install curl ca-certificates
COPY install-functions.sh /tmp/mole-install-functions.sh

# Containers run the executables directly. Extract the verified package
# without running its systemd post-install hooks in the build stage.
FROM builder AS singbox
RUN bash -c 'source /tmp/mole-install-functions.sh; mole_download_singbox /tmp/sing-box.deb' && \
    dpkg-deb -x /tmp/sing-box.deb /tmp/package

FROM builder AS hy2
RUN bash -c 'source /tmp/mole-install-functions.sh; mole_download_hy2 /tmp/hysteria'

FROM debian:bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get -qqy install python3 ca-certificates openssl iproute2 curl && \
    rm -rf /var/lib/apt/lists/* && \
    mkdir -p /etc/sing-box /etc/hysteria /etc/mole /var/log/mole

COPY --from=singbox /tmp/package/usr/bin/sing-box /usr/local/bin/sing-box
COPY --from=hy2 /tmp/hysteria /usr/local/bin/hysteria
COPY brutal-keeper.py /usr/local/bin/mole-brutal-keeper
COPY configure.py /usr/local/bin/mole-configure
COPY entrypoint.sh /usr/local/bin/mole-entrypoint

RUN chmod 755 /usr/local/bin/mole-brutal-keeper /usr/local/bin/mole-entrypoint && \
    chmod 755 /usr/local/bin/sing-box /usr/local/bin/hysteria

ENV MOLE_DEFAULT_MBPS=100 \
    MOLE_DEFAULT_GAIN=20

EXPOSE 443/tcp 443/udp

VOLUME ["/etc/mole"]

ENTRYPOINT ["/usr/local/bin/mole-entrypoint"]
