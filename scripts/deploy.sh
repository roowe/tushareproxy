#!/usr/bin/env bash
#
# Docker 部署脚本：本地构建目标架构镜像，通过 SSH 传输到远端主机并用 docker compose 启动。
# 端口直接暴露，不经过 Nginx 代理。
#
# 用法：
#   ./scripts/deploy.sh user@host              # 默认 linux/amd64
#   ./scripts/deploy.sh user@host arm64        # linux/arm64
#
# 可用环境变量：
#   REMOTE_DIR   远端部署目录（默认 ~/tushareproxy）
#   SSH_PORT     ssh 端口（默认 22）
#   PORT         远端宿主机暴露端口（默认 1155）
#   START=1      部署完成后自动执行远端 docker compose up -d --no-build
#   SKIP_BUILD=1 跳过本地构建，直接推送本地已有 tushareproxy:latest 镜像
#
set -euo pipefail

# --- 参数 ---
HOST="${1:-}"
ARCH="${2:-amd64}"
if [[ -z "$HOST" ]]; then
  echo "用法: ./scripts/deploy.sh user@host [arch]"
  echo "例如: ./scripts/deploy.sh ubuntu@1.2.3.4"
  exit 1
fi

REMOTE_DIR="${REMOTE_DIR:-tushareproxy}"   # 相对 => 远端 HOME 下；也可写绝对路径
SSH_PORT="${SSH_PORT:-22}"
PORT="${PORT:-1155}"
IMAGE_NAME="tushareproxy:latest"

# --- 定位项目根目录 ---
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT_DIR"

VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
BUILD_TIME="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

# --- 本地构建 Docker 镜像 ---
if [[ "${SKIP_BUILD:-}" != "1" ]]; then
  echo "==> 本地构建镜像 ${IMAGE_NAME} (linux/${ARCH}, version=${VERSION})"
  docker buildx build \
    --platform "linux/${ARCH}" \
    --build-arg "VERSION=${VERSION}" \
    --build-arg "BUILD_TIME=${BUILD_TIME}" \
    -t "${IMAGE_NAME}" \
    --load \
    .
fi

SSH=(ssh -p "${SSH_PORT}")
SCP=(scp -P "${SSH_PORT}")

echo "==> 初始化远端目录 ${HOST}:${REMOTE_DIR}"
"${SSH[@]}" "$HOST" "mkdir -p '${REMOTE_DIR}' '${REMOTE_DIR}/data' '${REMOTE_DIR}/logs'"

echo "==> 上传 docker-compose.yml 与 proxy.json.example"
"${SCP[@]}" "${ROOT_DIR}/docker-compose.yml" "${ROOT_DIR}/proxy.json.example" "${HOST}:${REMOTE_DIR}/"

echo "==> 推送镜像 ${IMAGE_NAME} 到 ${HOST}"
docker save "${IMAGE_NAME}" | gzip | "${SSH[@]}" "$HOST" 'gunzip | docker load'

if [[ "${START:-}" == "1" ]]; then
  echo "==> 远端后台启动容器 (PORT=${PORT})"
  "${SSH[@]}" "$HOST" "cd '${REMOTE_DIR}' && PORT='${PORT}' docker compose up -d --no-build && docker compose ps"
fi

echo ""
echo "==> 部署完成 -> ${HOST}:${REMOTE_DIR}"
if [[ "${START:-}" != "1" ]]; then
  echo "    后台启动： ssh -p ${SSH_PORT} ${HOST} \"cd ${REMOTE_DIR} && PORT=${PORT} docker compose up -d --no-build\""
fi
echo "    开机自启： 容器已配 restart: unless-stopped；确保远端 Docker 开机自启即可："
echo "               ssh -p ${SSH_PORT} ${HOST} \"systemctl enable docker\""
echo "    查看状态： ssh -p ${SSH_PORT} ${HOST} \"cd ${REMOTE_DIR} && docker compose ps\""
echo "    查看日志： ssh -p ${SSH_PORT} ${HOST} \"cd ${REMOTE_DIR} && docker compose logs -f --tail=100\"  (Ctrl+C 仅退出查看，不影响后台运行)"
echo "    停止服务： ssh -p ${SSH_PORT} ${HOST} \"cd ${REMOTE_DIR} && docker compose down\""
