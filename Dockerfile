# Build from the ballast repository root:
#
#   docker build -t ghcr.io/tagwright/ballast:dev .
#
# courier is consumed as a published module (github.com/tagwright/courier).
# GOPRIVATE makes the build fetch tagwright's own modules directly from their
# source rather than through the public module proxy; go.sum still verifies
# their integrity.

FROM golang:1.25.14 AS build

ENV GOPRIVATE=github.com/tagwright/*

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

RUN CGO_ENABLED=0 go build -buildvcs=false -ldflags "-s -w -X main.version=$(cat VERSION)" -o /out/ballast ./cmd/ballast

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

# Alpine's packaged restic lags upstream. Pull a current,
# checksum-verified release straight from GitHub instead. This targets
# linux/amd64 only (the server this image runs on); arm64 support is a
# follow-up if it's ever needed.
ARG RESTIC_VERSION=0.20.0
ARG RESTIC_SHA256=0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7

RUN apk add --no-cache ca-certificates tzdata bzip2 wget openssh-client \
    && wget -O /tmp/restic.bz2 "https://github.com/restic/restic/releases/download/v${RESTIC_VERSION}/restic_${RESTIC_VERSION}_linux_amd64.bz2" \
    && echo "${RESTIC_SHA256}  /tmp/restic.bz2" | sha256sum -c - \
    && bunzip2 /tmp/restic.bz2 \
    && mv /tmp/restic /usr/local/bin/restic \
    && chmod +x /usr/local/bin/restic \
    && restic version \
    && apk del bzip2 wget

# openssh-client above is not for Ballast itself (it never shells out to
# ssh directly): restic's sftp backend does, execing the "ssh" binary on
# PATH to open the SFTP session for any "sftp:user@host:path" destination.
# Without it, an sftp: destination is accepted as config (Destination.URL
# is opaque, engine-native syntax Ballast never parses) but every restic
# invocation against it fails at the "ssh: executable file not found in
# $PATH" step. See test/integration/run-sftp.sh.

COPY --from=build /out/ballast /usr/local/bin/ballast

ENTRYPOINT ["ballast"]
CMD ["daemon"]
