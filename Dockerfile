# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/mcp-server ./cmd/mcp-server && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/mock-server ./cmd/mock-server

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata && \
    adduser -D -u 10001 -H -s /sbin/nologin sniper

ENV TZ=Asia/Seoul

WORKDIR /app

COPY --from=builder /out/mcp-server /app/mcp-server
COPY --from=builder /out/mock-server /app/mock-server
COPY configs/ /app/configs/

USER 10001:10001

EXPOSE 8080

ENTRYPOINT ["/app/mcp-server"]
