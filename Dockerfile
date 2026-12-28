FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /armpay .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata sqlite && adduser -D -H -u 10001 armpay && mkdir -p /data && chown armpay /data
COPY --from=build /armpay /usr/local/bin/armpay
USER armpay
ENV ARMPAY_DB=/data/armpay.db GOMEMLIMIT=150MiB
VOLUME ["/data"]
EXPOSE 8095
HEALTHCHECK --interval=30s --timeout=8s --retries=3 CMD wget --no-check-certificate -qO- https://127.0.0.1:8095/health || wget -qO- http://127.0.0.1:8095/health || exit 1
ENTRYPOINT ["/usr/local/bin/armpay"]
