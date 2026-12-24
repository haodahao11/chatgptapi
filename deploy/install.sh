#!/usr/bin/env bash
set -euo pipefail

REPO_OWNER="${REPO_OWNER:-haodahao11}"
REPO_NAME="${REPO_NAME:-chatgptapi}"
BRANCH="${BRANCH:-main}"
INSTALL_DIR="${INSTALL_DIR:-/opt/chatgpt2api}"
PORT="${CHATGPT2API_PORT:-${PORT:-}}"
THREAD_TOKENS="${CHATGPT2API_THREAD_TOKENS:-}"
AUTH_KEY="${CHATGPT2API_AUTH_KEY:-}"
IMAGE="${CHATGPT2API_IMAGE:-ghcr.io/${REPO_OWNER}/${REPO_NAME}:latest}"
GIT_REPOSITORY="${CHATGPT2API_GIT_REPOSITORY:-https://github.com/${REPO_OWNER}/${REPO_NAME}}"
RELEASE_REPOSITORY="${CHATGPT2API_RELEASE_REPOSITORY:-${REPO_OWNER}/${REPO_NAME}}"
DOCKER_GID="${CHATGPT2API_DOCKER_GID:-}"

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

if [[ -z "${AUTH_KEY}" ]]; then
  AUTH_KEY="$(read_existing CHATGPT2API_AUTH_KEY)"
fi
if [[ -z "${AUTH_KEY}" ]]; then
  AUTH_KEY="$(read_existing CHATGPT2API_GO_API_KEY)"
fi
if [[ -z "${AUTH_KEY}" ]]; then
  AUTH_KEY="$(generate_key)"
fi
if [[ -z "${THREAD_TOKENS}" ]]; then
  THREAD_TOKENS="$(read_existing CHATGPT2API_THREAD_TOKENS)"
  THREAD_TOKENS="${THREAD_TOKENS:-120}"
fi
if [[ -z "${PORT}" ]]; then
  PORT="$(read_existing CHATGPT2API_PORT)"
  PORT="${PORT:-3000}"
fi
[[ "${THREAD_TOKENS}" =~ ^[0-9]+$ && "${THREAD_TOKENS}" -ge 1 ]] || { echo 'CHATGPT2API_THREAD_TOKENS 必须是正整数。' >&2; exit 1; }

need_cmd curl
need_cmd docker
docker compose version >/dev/null 2>&1 || { echo '未找到 Docker Compose v2。' >&2; exit 1; }
if [[ "${INSTALL_DIR}" != /* ]]; then
  INSTALL_DIR="$(pwd)/${INSTALL_DIR}"
fi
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
if [[ -n "$(read_existing DATABASE_URL)" ]]; then
  echo "检测到旧 DATABASE_URL 配置。Go 不会读取或迁移该外部数据库，请先从 Python 面板导出需要保留的数据。"
fi

(cd "${INSTALL_DIR}" && docker compose pull && docker compose up -d)
echo "ChatGPTAPI 已启动：http://localhost:${PORT}"
echo "管理员密钥：${AUTH_KEY}"
