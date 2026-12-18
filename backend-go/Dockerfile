# syntax=docker/dockerfile:1
FROM golang:1.24-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/omnidesk-server ./cmd/server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
ENV TZ=Asia/Shanghai
WORKDIR /app
COPY --from=builder /out/omnidesk-server /app/omnidesk-server
COPY configs/config.yaml /app/configs/config.yaml
EXPOSE 8091 8092 50052
ENTRYPOINT ["/app/omnidesk-server"]
