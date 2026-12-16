# Multi-stage, multi-arch build:
#   docker buildx build --platform linux/amd64,linux/arm64,linux/arm/v7 -t waynejz/teslamate-addr-fix .
# The build stage runs natively and cross-compiles, so no emulation is needed.
# Where proxy.golang.org is unreachable (e.g. mainland China), pass a mirror:
#   --build-arg GOPROXY=https://goproxy.cn,direct
# and, where the Alpine CDN is slow, an Alpine package mirror:
#   --build-arg ALPINE_MIRROR=https://mirrors.aliyun.com/alpine
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
# Go module proxy used by `go mod download`; ARGs are visible to RUN as env vars.
ARG GOPROXY=https://proxy.golang.org,direct
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} \
    go build -trimpath -ldflags="-s -w" -o /out/teslamate-addr-fix .

FROM alpine:3.22
# apk upgrade: the alpine:3.22 tag is rebuilt only now and then, so pick up
# package security fixes (busybox, OpenSSL, ...) released since.
# ca-certificates: HTTPS to openstreetmap; tzdata: honour TZ in log timestamps
# ALPINE_MIRROR replaces dl-cdn.alpinelinux.org/alpine for this build only;
# the image keeps the default /etc/apk/repositories.
ARG ALPINE_MIRROR=
RUN repos=/etc/apk/repositories \
    && if [ -n "$ALPINE_MIRROR" ]; then \
        sed "s#https://dl-cdn.alpinelinux.org/alpine#${ALPINE_MIRROR%/}#" \
            /etc/apk/repositories > /tmp/repositories \
        && repos=/tmp/repositories; \
    fi \
    && apk upgrade --no-cache --repositories-file "$repos" \
    && apk add --no-cache --repositories-file "$repos" ca-certificates tzdata \
    && rm -f /tmp/repositories \
    && adduser -D -H app \
    && mkdir /app && chown app /app
ENV TZ=Asia/Shanghai
ENV TESLAMATE_ADDR_FIX_ENV=docker
WORKDIR /app
COPY --from=build /out/teslamate-addr-fix /usr/local/bin/teslamate-addr-fix
USER app
ENTRYPOINT ["teslamate-addr-fix"]
