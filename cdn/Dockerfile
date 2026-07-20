FROM golang:1.25-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cdn ./cdn
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/authman-cdn ./cdn/cmd/authman-cdn

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S authman \
    && adduser -S -G authman -h /var/lib/authman-cdn authman \
    && mkdir -p /var/lib/authman-cdn \
    && chown -R authman:authman /var/lib/authman-cdn
COPY --from=build /out/authman-cdn /usr/local/bin/authman-cdn
USER authman
EXPOSE 8080
VOLUME ["/var/lib/authman-cdn"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:8080/readyz || exit 1
ENTRYPOINT ["/usr/local/bin/authman-cdn"]
