# SPDX-License-Identifier: Apache-2.0
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags "-s -w -X main.Version=${VERSION}" -o /out/starport ./cmd/starport

FROM alpine:3.21
RUN apk add --no-cache ca-certificates \
    && addgroup -g 10001 -S starport \
    && adduser -u 10001 -S -G starport -H starport \
    && install -d -o starport -g starport -m 0700 /data
COPY --from=build /out/starport /usr/local/bin/starport
USER 10001:10001
ENV STARPORT_BIND=0.0.0.0 \
    STARPORT_PORT=17500 \
    STARPORT_DB=/data/starport.db
VOLUME /data
EXPOSE 17500
HEALTHCHECK --interval=30s --timeout=5s \
    CMD wget -q -O /dev/null "http://127.0.0.1:${STARPORT_PORT}/v1/health" || exit 1
ENTRYPOINT ["starport"]
CMD ["daemon"]
