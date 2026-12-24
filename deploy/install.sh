#!/usr/bin/env bash
set -euo pipefail

REPO_OWNER="${REPO_OWNER:-haodahao11}"
REPO_NAME="${REPO_NAME:-chatgptapi}"
BRANCH="${BRANCH:-main}"
INSTALL_DIR="${INSTALL_DIR:-}"
PORT="${CHATGPT2API_PORT:-${PORT:-}}"
THREAD_TOKENS="${CHATGPT2API_THREAD_TOKENS:-${THREAD_TOKENS:-}}"
AUTH_KEY="${CHATGPT2API_AUTH_KEY:-${AUTH_KEY:-}}"
IMAGE="${CHATGPT2API_IMAGE:-}"
GIT_REPOSITORY="${CHATGPT2API_GIT_REPOSITORY:-https://github.com/${REPO_OWNER}/${REPO_NAME}}"
RELEASE_REPOSITORY="${CHATGPT2API_RELEASE_REPOSITORY:-${REPO_OWNER}/${REPO_NAME}}"
DOCKER_GID="${CHATGPT2API_DOCKER_GID:-}"
UPDATE_ENABLED="${CHATGPT2API_UPDATE_ENABLED:-}"
NON_INTERACTIVE="${NON_INTERACTIVE:-0}"
ASSUME_YES="${ASSUME_YES:-0}"
AUTH_KEY_GENERATED=0
INTERACTIVE=1
UI_DEV="/dev/tty"

usage() {
  cat <<'EOF'
ChatGPTAPI Go 安装脚本

交互式安装：
  curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo bash

非交互安装：
  curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo NON_INTERACTIVE=1 bash

参数：
  --install-dir PATH       部署目录，默认 /opt/chatgpt2api
  --branch BRANCH          安装脚本/Compose 分支，默认 main
  --port PORT              Web/API 端口，默认 3000
  --thread-tokens N        线程池容量，默认 120
  --auth-key KEY           管理员密钥，不填则自动生成
  --image IMAGE            Docker 镜像，默认 ghcr.io/haodahao11/chatgptapi:latest
  --disable-update         关闭面板一键更新接口
  --yes, -y                跳过交互和旧容器删除确认
  --non-interactive        使用默认值，不读取终端输入
  -h, --help               显示帮助
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --install-dir)
      [[ $# -ge 2 ]] || { echo "--install-dir 缺少参数" >&2; exit 1; }
      INSTALL_DIR="$2"
      shift 2
      ;;
    --branch)
      [[ $# -ge 2 ]] || { echo "--branch 缺少参数" >&2; exit 1; }
      BRANCH="$2"
      shift 2
      ;;
    --port)
      [[ $# -ge 2 ]] || { echo "--port 缺少参数" >&2; exit 1; }
      PORT="$2"
      shift 2
      ;;
    --thread-tokens)
      [[ $# -ge 2 ]] || { echo "--thread-tokens 缺少参数" >&2; exit 1; }
      THREAD_TOKENS="$2"
      shift 2
      ;;
    --auth-key)
      [[ $# -ge 2 ]] || { echo "--auth-key 缺少参数" >&2; exit 1; }
      AUTH_KEY="$2"
      shift 2
      ;;
    --image)
      [[ $# -ge 2 ]] || { echo "--image 缺少参数" >&2; exit 1; }
      IMAGE="$2"
      shift 2
      ;;
    --disable-update)
      UPDATE_ENABLED="false"
      shift
      ;;
    --yes|-y)
      ASSUME_YES=1
      NON_INTERACTIVE=1
      shift
      ;;
    --non-interactive)
      NON_INTERACTIVE=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "未知参数：$1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

if [[ "${NON_INTERACTIVE}" == "1" || "${ASSUME_YES}" == "1" ]] || ! (exec </dev/tty) 2>/dev/null; then
  INTERACTIVE=0
fi

prompt_input() {
  local label="$1"
  local default="${2-}"
  local answer=""
  if [[ "${INTERACTIVE}" != "1" ]]; then
    printf '%s' "${default}"
    return
  fi
  printf '%s [%s]: ' "${label}" "${default}" >"${UI_DEV}"
  IFS= read -r answer <"${UI_DEV}" || answer=""
  printf '%s' "${answer:-${default}}"
}

normalize_bool() {
  local value
  value="$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')"
  case "${value}" in
    0|false|no|n|off|否) printf 'false' ;;
    *) printf 'true' ;;
  esac
}

read_existing() {
  local name="$1"
  local file="${INSTALL_DIR}/.env"
  # 仅复用已经运行过 Go 版本的配置，不把旧 Python 配置带入新部署。
  [[ -f "${INSTALL_DIR}/data/go-admin.db" && -f "${file}" ]] || return 0
  sed -n "s/^${name}=//p" "${file}" | tail -n 1
}

generate_key() {
  if command -v openssl >/dev/null 2>&1; then
    printf '%s' "$(openssl rand -base64 32 | tr -d '=+/' | cut -c1-43)"
  else
    printf '%s' "$(date +%s%N)$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
  fi
}

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || { echo "缺少命令：$1" >&2; exit 1; }
}

if [[ -z "${INSTALL_DIR}" ]]; then
  if [[ -f /opt/chatgpt2api/data/go-admin.db ]]; then
    INSTALL_DIR="/opt/chatgpt2api"
  elif [[ -f /opt/chatgptapi/data/go-admin.db ]]; then
    INSTALL_DIR="/opt/chatgptapi"
  else
    INSTALL_DIR="/opt/chatgpt2api"
  fi
fi

if [[ "${INTERACTIVE}" == "1" ]]; then
  echo "ChatGPTAPI Go Docker 部署"
  echo "当前使用 Docker + SQLite，数据会保存在部署目录的 data/ 中。"
  INSTALL_DIR="$(prompt_input "部署目录" "${INSTALL_DIR}")"
fi
if [[ "${INSTALL_DIR}" != /* ]]; then
  INSTALL_DIR="$(pwd)/${INSTALL_DIR}"
fi

if [[ -z "${AUTH_KEY}" ]]; then
  AUTH_KEY="$(read_existing CHATGPT2API_AUTH_KEY)"
fi
if [[ -z "${AUTH_KEY}" ]]; then
  AUTH_KEY="$(read_existing CHATGPT2API_GO_API_KEY)"
fi
if [[ -z "${PORT}" ]]; then
  PORT="$(read_existing CHATGPT2API_PORT)"
  PORT="${PORT:-3000}"
fi
if [[ -z "${THREAD_TOKENS}" ]]; then
  THREAD_TOKENS="$(read_existing CHATGPT2API_THREAD_TOKENS)"
  THREAD_TOKENS="${THREAD_TOKENS:-120}"
fi
if [[ -z "${UPDATE_ENABLED}" ]]; then
  UPDATE_ENABLED="$(read_existing CHATGPT2API_UPDATE_ENABLED)"
  UPDATE_ENABLED="${UPDATE_ENABLED:-true}"
fi

if [[ "${INTERACTIVE}" == "1" ]]; then
  PORT="$(prompt_input "Web/API 端口" "${PORT}")"
  THREAD_TOKENS="$(prompt_input "线程池容量" "${THREAD_TOKENS}")"
  if [[ -z "${AUTH_KEY}" ]]; then
    AUTH_KEY="$(prompt_input "管理员密钥（留空自动生成）" "")"
  fi
  UPDATE_DEFAULT="Y"
  if [[ "${UPDATE_ENABLED}" == "false" ]]; then
    UPDATE_DEFAULT="N"
  fi
  UPDATE_ENABLED="$(normalize_bool "$(prompt_input "启用面板一键更新（需要 Docker socket）[Y/n]" "${UPDATE_DEFAULT}")")"
fi

if [[ -z "${IMAGE}" ]]; then
  IMAGE="$(read_existing CHATGPT2API_IMAGE)"
  IMAGE="${IMAGE:-ghcr.io/${REPO_OWNER}/${REPO_NAME}:latest}"
fi
UPDATE_ENABLED="$(normalize_bool "${UPDATE_ENABLED}")"
if [[ -z "${AUTH_KEY}" ]]; then
  AUTH_KEY="$(generate_key)"
  AUTH_KEY_GENERATED=1
fi
[[ "${PORT}" =~ ^[0-9]+$ && "${PORT}" -ge 1 && "${PORT}" -le 65535 ]] || { echo '端口必须是 1 到 65535 的整数。' >&2; exit 1; }
[[ "${THREAD_TOKENS}" =~ ^[0-9]+$ && "${THREAD_TOKENS}" -ge 1 ]] || { echo 'CHATGPT2API_THREAD_TOKENS 必须是正整数。' >&2; exit 1; }

need_cmd curl
need_cmd docker
docker compose version >/dev/null 2>&1 || { echo '未找到 Docker Compose v2，请先安装 Docker Compose。' >&2; exit 1; }
if [[ -z "${DOCKER_GID}" && -S /var/run/docker.sock ]]; then
  DOCKER_GID="$(stat -c '%g' /var/run/docker.sock 2>/dev/null || true)"
fi
DOCKER_GID="${DOCKER_GID:-999}"

mkdir -p "${INSTALL_DIR}/data"
if ! chown -R 100:101 "${INSTALL_DIR}/data"; then
  echo "无法设置 ${INSTALL_DIR}/data 的容器用户权限（100:101），请以 root 执行安装脚本。" >&2
  exit 1
fi
curl -fsSL "https://raw.githubusercontent.com/${REPO_OWNER}/${REPO_NAME}/${BRANCH}/docker-compose.yml" -o "${INSTALL_DIR}/docker-compose.yml"

ENV_FILE="${INSTALL_DIR}/.env"
upsert_env() {
  local name="$1" value="$2" file="${ENV_FILE}" temp
  temp="${file}.tmp"
  if [[ -f "${file}" ]] && grep -q "^${name}=" "${file}"; then
    awk -v key="${name}" -v val="${value}" 'BEGIN{updated=0} $0 ~ "^" key "=" {if (!updated) {print key "=" val; updated=1}; next} {print} END{if (!updated) print key "=" val}' "${file}" >"${temp}"
  else
    { [[ -f "${file}" ]] && cat "${file}"; printf '%s=%s\n' "${name}" "${value}"; } >"${temp}"
  fi
  mv "${temp}" "${file}"
}
touch "${ENV_FILE}"
legacy_keys='^(DATABASE_URL|DATABASE_MODE|POSTGRES_DB|POSTGRES_USER|POSTGRES_PASSWORD|CHATGPT2API_KEY_ENCRYPTION_SECRET|CHATGPT2API_BASE_URL|CHATGPT2API_ALLOW_SYSTEM_PROXY|CHATGPT2API_PROXY_URL)='
awk -v pattern="${legacy_keys}" '$0 !~ pattern { print }' "${ENV_FILE}" >"${ENV_FILE}.clean"
mv "${ENV_FILE}.clean" "${ENV_FILE}"
upsert_env CHATGPT2API_PORT "${PORT}"
upsert_env CHATGPT2API_AUTH_KEY "${AUTH_KEY}"
upsert_env CHATGPT2API_GO_API_KEY "${AUTH_KEY}"
upsert_env CHATGPT2API_THREAD_TOKENS "${THREAD_TOKENS}"
upsert_env CHATGPT2API_IMAGE "${IMAGE}"
upsert_env CHATGPT2API_INSTALL_DIR "${INSTALL_DIR}"
upsert_env CHATGPT2API_DOCKER_GID "${DOCKER_GID}"
upsert_env CHATGPT2API_UPDATE_ENABLED "${UPDATE_ENABLED}"
upsert_env CHATGPT2API_GIT_REPOSITORY "${GIT_REPOSITORY}"
upsert_env CHATGPT2API_RELEASE_REPOSITORY "${RELEASE_REPOSITORY}"
upsert_env CHATGPT2API_DATA_DIR "./data"
upsert_env TZ "Asia/Shanghai"
chmod 600 "${INSTALL_DIR}/.env"

if [[ -f "${INSTALL_DIR}/data/chatgpt2api.db" && ! -f "${INSTALL_DIR}/data/go-admin.db" ]]; then
  echo "检测到旧 Python SQLite 数据库。Go 不会读取或迁移该数据库，请在切换前从 Python 面板导出需要保留的账号、用户密钥和设置。"
elif [[ -d "${INSTALL_DIR}/data" && ! -f "${INSTALL_DIR}/data/go-admin.db" ]]; then
  echo "未发现 Go 数据库 data/go-admin.db。Go 首次启动会创建自己的数据库。"
fi

if docker ps -a --format '{{.Names}}' 2>/dev/null | grep -Fxq 'chatgpt2api'; then
  compose_project="$(docker inspect -f '{{ with index .Config.Labels "com.docker.compose.project" }}{{ . }}{{ end }}' chatgpt2api 2>/dev/null || true)"
  if [[ -z "${compose_project}" ]]; then
    if [[ "${ASSUME_YES}" == "1" ]]; then
      docker rm -f chatgpt2api >/dev/null
    elif [[ "${INTERACTIVE}" == "1" ]]; then
      answer="$(prompt_input "检测到旧 docker run 容器 chatgpt2api，切换到 Compose 需要删除旧容器（data/ 保留）。继续？[y/N]" "N")"
      if [[ ! "${answer}" =~ ^[Yy] ]]; then
        echo "已取消。请先执行 docker rm -f chatgpt2api 后重试。" >&2
        exit 1
      fi
      docker rm -f chatgpt2api >/dev/null
    else
      echo "检测到非 Compose 容器 chatgpt2api。请先执行 docker rm -f chatgpt2api 后重试。" >&2
      exit 1
    fi
  fi
fi

(cd "${INSTALL_DIR}" && docker compose pull && docker compose up -d)
echo ""
echo "ChatGPTAPI 已启动：http://localhost:${PORT}"
if [[ "${AUTH_KEY_GENERATED}" == "1" ]]; then
  echo "已生成管理员密钥：${AUTH_KEY}"
else
  echo "管理员密钥：已保存在 ${INSTALL_DIR}/.env"
fi
if [[ "${UPDATE_ENABLED}" == "true" && -S /var/run/docker.sock ]]; then
  echo "面板一键更新：已启用"
elif [[ "${UPDATE_ENABLED}" == "true" ]]; then
  echo "面板一键更新：未启用（未发现 /var/run/docker.sock）"
else
  echo "面板一键更新：已关闭"
fi
echo "部署目录：${INSTALL_DIR}"
echo "数据目录：${INSTALL_DIR}/data"
