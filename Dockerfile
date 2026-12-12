# PK95 Time as a container for PK95 Core (ghcr.io/philippkuhlmann/pk95-time) or standalone.
# Runs chronyd as an NTP server for the LAN. network_mode host: chronyd binds its own server
# address on the LXC's interface (port 123/udp). Admin API on port 8123.
#
# Capabilities: NET_ADMIN (add the server address with `ip addr` in the "managed" IP mode) and
# NET_RAW (arping/ndisc6 for the conflict check). No SYS_TIME: chronyd runs with -x and never sets
# the clock; the Proxmox host keeps the clock and takes its time from external sources.

# The build stage runs on the builder's platform and cross-compiles (faster than Go under QEMU).
FROM --platform=$BUILDPLATFORM golang:1.26.12-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=1.1.1
ARG TARGETOS=linux
ARG TARGETARCH=amd64
# Pure Go (modernc.org/sqlite): static binary, builds for arm64 without cgo.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
	go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/pk95time .

FROM debian:trixie-slim
# chrony: chronyd/chronyc (Debian creates the user _chrony). iproute2: ip addr. iputils-arping and
# ndisc6: duplicate address detection. tzdata: leap-seconds.list for chrony's leapseclist.
RUN apt-get update \
	&& apt-get install -y --no-install-recommends ca-certificates tzdata chrony iproute2 iputils-arping ndisc6 \
	&& rm -rf /var/lib/apt/lists/* /etc/chrony/chrony.conf /etc/chrony/sources.d /etc/chrony/conf.d
COPY --from=build /out/pk95time /usr/local/bin/pk95time

# Database, chrony's drift file and the NTS keys survive a new image.
VOLUME ["/var/lib/pk95time"]
ENV PK95TIME_LISTEN=0.0.0.0:8123 \
	PK95TIME_DATA_DIR=/var/lib/pk95time
EXPOSE 8123 123/udp
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/pk95time"]
