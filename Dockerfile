FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
ARG BUILD_TIME=unknown

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.buildTime=${BUILD_TIME}" \
    -o /out/tushareproxy .

FROM alpine:3

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /app

COPY --from=builder /out/tushareproxy /app/tushareproxy
COPY proxy.json.example /app/proxy.json
# 容器内默认输出到 stdout，方便 docker logs 查看并由 Docker 接管日志轮转
RUN sed -i 's/"output": "[^"]*"/"output": "console"/' /app/proxy.json \
    && mkdir -p /app/data /app/logs

EXPOSE 1155

ENTRYPOINT ["/app/tushareproxy"]
CMD ["/app/proxy.json"]
