# syntax=docker/dockerfile:1

# The Qdrant server the standalone image carries, pinned by the digest of
# the official multi-platform image; keep the version equal to the qdrant
# service in docker-compose.yml.
ARG QDRANT_VERSION=v1.15.5@sha256:0fb8897412abc81d1c0430a899b9a81eb8328aa634e7242d1bc804c1fe8fe863

FROM golang:1.27.3-bookworm AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Build on glibc, not alpine: the confidential-inference-sdk's purego/fakecgo
# leaves the binary dynamically linked even with CGO off, and an alpine build
# stamps the musl loader into an ELF whose NEEDED sonames (libdl.so.2,
# libpthread.so.0) only glibc ships — it execs on neither libc, and the
# Debian runtime only sees "not found". Assert the interpreter stays one the
# runtime provides.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/app ./cmd/enclava \
	&& interp="$(readelf -l /out/app | sed -n 's/.*interpreter: \(.*\)]$/\1/p')" \
	&& case "$interp" in "" | /lib64/ld-linux-x86-64.so.2) ;; *) echo "app requests a loader the runtime lacks: $interp" >&2; exit 1 ;; esac

FROM qdrant/qdrant:${QDRANT_VERSION} AS qdrant

# The shared runtime: tools, user and binaries. No entrypoint here — the two
# final stages below supply one. Debian, the base Qdrant's own image uses,
# because its server binary is linked against glibc.
FROM debian:13-slim AS runtime-base

RUN apt-get update \
	&& DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates wget poppler-utils tesseract-ocr tesseract-ocr-eng bubblewrap \
	&& rm -rf /var/lib/apt/lists/* \
	&& groupadd -g 10001 app \
	&& useradd -m -u 10001 -g app app \
	&& install -d -o app -g app /data /run/enclava-extract

COPY --from=build /out/app /usr/local/bin/app
COPY docker/enclava-go-cap-entrypoint /usr/local/bin/enclava-go-cap-entrypoint
RUN chmod 0555 /usr/local/bin/app /usr/local/bin/enclava-go-cap-entrypoint

# The app alone: Compose runs it beside its own PostgreSQL and Qdrant
# services, and as the extract-worker sidecar. Build with --target runtime.
FROM runtime-base AS runtime

USER 10001:10001
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/enclava-go-cap-entrypoint"]

# Default, and the image that is published: the app with its own PostgreSQL
# and Qdrant in one container, for a deployment that can reach neither from
# outside (an attested enclave).
FROM runtime-base AS standalone

USER 0
# No cluster at install time: the entrypoint creates it on the encrypted
# volume. libunwind8 is what the Qdrant binary needs beyond the base.
RUN apt-get update \
	&& DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends postgresql-common \
	&& sed -ri 's/#(create_main_cluster) .*$/\1 = false/' /etc/postgresql-common/createcluster.conf \
	&& DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends postgresql-17 libunwind8 \
	&& rm -rf /var/lib/apt/lists/*
COPY --from=qdrant /qdrant/qdrant /usr/local/bin/qdrant
COPY docker/standalone-entrypoint.sh /usr/local/bin/standalone-entrypoint.sh
RUN chmod 0555 /usr/local/bin/qdrant /usr/local/bin/standalone-entrypoint.sh

USER 10001:10001
EXPOSE 8080
# The encrypted volume an attested deployment bind-mounts; it must be a
# VOLUME or the read-only-root startup fails to mount it.
VOLUME ["/data"]

ENTRYPOINT ["/usr/local/bin/standalone-entrypoint.sh"]
