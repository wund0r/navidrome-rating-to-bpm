FROM golang:1-alpine AS builder
LABEL org.opencontainers.image.source https://github.com/wund0r/navidrome-rating-to-bpm

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /out/nd-ratings-to-bpm .

FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY --from=builder /out/nd-ratings-to-bpm /usr/local/bin/nd-ratings-to-bpm

ENTRYPOINT ["/usr/local/bin/nd-ratings-to-bpm"]
