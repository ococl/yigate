#!/usr/bin/env bash
set -euo pipefail

# check-image-smoke.sh — 构建出的镜像必须能真正启动并响应 /health。
# 用法: check-image-smoke.sh <image:tag> [超时秒数]
#
# 产物校验只比对文件名与校验和，无法发现“镜像构建成功但启动即崩”的情况
# （entrypoint 改动、缺 CA 证书、prebuilt 阶段拷错文件等）。这里起一个临时
# 容器、轮询匿名探活接口，确认进程活着、配置能生成、管理端口在工作。
#
# 容器用匿名探活，不需要代理凭据；端口绑到回环的随机高位端口，不占用业务端口。

IMAGE="${1:-}"
TIMEOUT="${2:-60}"

if [[ -z "${IMAGE}" ]]; then
  echo "用法: $0 <image:tag> [超时秒数]" >&2
  exit 1
fi

NAME="yigate-smoke-$$-${RANDOM}"
LOG_FILE="$(mktemp)"
cleanup() {
  docker rm -f "${NAME}" >/dev/null 2>&1 || true
  rm -f "${LOG_FILE}"
}
trap cleanup EXIT

echo "--- Smoke testing ${IMAGE} ---"

# 不映射任何宿主端口：冒烟只需确认进程存活，用容器内 wget 访问 /health 即可，
# 避免在共享 runner 上抢端口。只读根文件系统与线上 compose 一致，
# data/logs 用 tmpfs 代替 bind mount——线上它们是 rw 挂载，首启要写默认配置。
if ! docker run -d --name "${NAME}" \
      --read-only \
      --security-opt no-new-privileges:true \
      --cap-drop ALL \
      --cap-add CHOWN --cap-add SETGID --cap-add SETUID \
      --tmpfs /tmp:size=16m,mode=1777 \
      --tmpfs /var/lib/yigate/data:size=8m,mode=0700 \
      --tmpfs /var/lib/yigate/logs:size=8m,mode=0700 \
      "${IMAGE}" >/dev/null 2>&1; then
  echo "error: 容器启动失败" >&2
  docker logs "${NAME}" 2>&1 | tail -n 30 >&2 || true
  exit 1
fi

deadline=$(( $(date +%s) + TIMEOUT ))
last_status=""
while [[ $(date +%s) -lt ${deadline} ]]; do
  # 容器已经退出（崩溃重启循环）不必等到超时。
  if [[ "$(docker inspect -f '{{.State.Running}}' "${NAME}" 2>/dev/null)" != "true" ]]; then
    echo "error: 容器在启动后退出" >&2
    docker logs "${NAME}" 2>&1 | tail -n 30 >&2 || true
    exit 1
  fi

  last_status="$(docker exec "${NAME}" /usr/bin/wget -q -O - -T 3 \
    http://127.0.0.1:8890/health 2>/dev/null || true)"
  if [[ "${last_status}" == "UP" ]]; then
    echo "smoke ok: /health -> UP"
    exit 0
  fi
  sleep 1
done

echo "error: ${TIMEOUT}s 内 /health 未返回 UP（最后响应: '${last_status}'）" >&2
docker logs "${NAME}" 2>&1 | tail -n 30 >&2 || true
exit 1
