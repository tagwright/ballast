# Build from the ballast repository root:
#
#   docker build -t ghcr.io/tagwright/ballast:dev .
#
# courier is consumed as a published module (github.com/tagwright/courier).
# GOPRIVATE makes the build fetch tagwright's own modules directly from their
# source rather than through the public module proxy; go.sum still verifies
# their integrity.

# Alpine's packaged restic lags upstream. Pull a current,
# checksum-verified release straight from GitHub instead. This targets
# linux/amd64 only (the server this image runs on); arm64 support is a
# follow-up if it's ever needed.
ARG RESTIC_VERSION=0.20.0
ARG RESTIC_SHA256=0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS restic

ARG RESTIC_VERSION
ARG RESTIC_SHA256

RUN apk add --no-cache ca-certificates bzip2 wget \
    && wget -O /tmp/restic.bz2 "https://github.com/restic/restic/releases/download/v${RESTIC_VERSION}/restic_${RESTIC_VERSION}_linux_amd64.bz2" \
    && echo "${RESTIC_SHA256}  /tmp/restic.bz2" | sha256sum -c - \
    && bunzip2 /tmp/restic.bz2 \
    && chmod +x /tmp/restic \
    && /tmp/restic version

FROM golang:1.26.12 AS modules

ENV GOPRIVATE=github.com/tagwright/*

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

FROM modules AS build

COPY . .

RUN CGO_ENABLED=0 go build -buildvcs=false -ldflags "-s -w -X main.version=$(cat VERSION)" -o /out/ballast ./cmd/ballast

# ballast, restic and what is linked into them ask that their license goes along.
# This collects the texts from the two binaries that ship, and stops the build at
# a module that has none. It is a stage of its own, so that a change to the source
# that leaves the binaries alone does not download restic's modules again.
FROM modules AS licenses

ARG RESTIC_VERSION

COPY LICENSE /out/doc/LICENSE
COPY scripts/licenses.sh /usr/local/bin/
COPY --from=restic /tmp/restic /out/bin/restic
COPY --from=build /out/ballast /out/bin/ballast
RUN licenses.sh module github.com/restic/restic "v${RESTIC_VERSION}" > /out/doc/LICENSE.restic \
    && licenses.sh notice /out/bin/* > /out/doc/NOTICE

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

LABEL org.opencontainers.image.source="https://github.com/tagwright/ballast"

# openssh-client is not for Ballast itself (it never shells out to
# ssh directly): restic's sftp backend does, execing the "ssh" binary on
# PATH to open the SFTP session for any "sftp:user@host:path" destination.
# Without it, an sftp: destination is accepted as config (Destination.URL
# is opaque, engine-native syntax Ballast never parses) but every restic
# invocation against it fails at the "ssh: executable file not found in
# $PATH" step. See test/integration/run-sftp.sh.
RUN apk add --no-cache ca-certificates tzdata openssh-client

COPY --from=licenses /out/bin/ /usr/local/bin/
COPY --from=licenses /out/doc/ /usr/share/doc/ballast/

# How ballast knows that it runs in this image, and that what lies outside a mount
# is its own and no data of the host's.
ENV BALLAST_IN_CONTAINER=true

ENTRYPOINT ["ballast"]
CMD ["daemon"]
