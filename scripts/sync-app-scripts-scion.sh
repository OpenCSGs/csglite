#!/usr/bin/env bash
# Sync embedded AI App install scripts to the Scion OpenCSG-Community/apps release.
set -euo pipefail

REPO_ROOT="$(CDPATH='' cd "$(dirname "$0")/.." && pwd)"
SCRIPTS_DIR="${REPO_ROOT}/internal/apps/scripts"
SCION_HOST="${SCION_HOST:-https://scion.opencsg.com}"
SCION_APPS_REPO="${SCION_APPS_REPO:-OpenCSG-Community/apps}"
SCION_APPS_TAG="${SCION_APPS_TAG:-v1}"
API="${SCION_HOST%/}/api/v1/repos/${SCION_APPS_REPO}/-"
REMOTE="${SCION_HOST%/}/${SCION_APPS_REPO}.git"
PUBLIC_BASE_URL="${SCION_HOST%/}/hub/v1/dl/${SCION_APPS_REPO}/download/${SCION_APPS_TAG}"

unset https_proxy http_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy 2>/dev/null || true

if [ -z "${SCION_TOKEN:-}" ] && [ -f "${REPO_ROOT}/local/secrets.env" ]; then
  # shellcheck source=/dev/null
  . "${REPO_ROOT}/local/secrets.env"
fi

: "${SCION_TOKEN:?Set SCION_TOKEN (or put it in local/secrets.env)}"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT
umask 077
AUTH_CFG="${TMPDIR}/auth.cfg"
printf 'header = "Authorization: Bearer %s"\n' "${SCION_TOKEN}" > "${AUTH_CFG}"
chmod 600 "${AUTH_CFG}"

STATUS="$(curl -sS -K "${AUTH_CFG}" -o /dev/null -w '%{http_code}' "${API}/releases/${SCION_APPS_TAG}")"
if [ "${STATUS}" = "404" ]; then
  ASKPASS="${TMPDIR}/askpass.sh"
  cat > "${ASKPASS}" <<'EOF'
#!/bin/sh
case "$1" in
  *Username*) printf '%s\n' "git" ;;
  *Password*) printf '%s\n' "${SCION_TOKEN}" ;;
esac
EOF
  chmod 700 "${ASKPASS}"
  if [ -z "$(SCION_TOKEN="${SCION_TOKEN}" GIT_ASKPASS="${ASKPASS}" GIT_TERMINAL_PROMPT=0 \
    git ls-remote --tags "${REMOTE}" "refs/tags/${SCION_APPS_TAG}")" ]; then
    SCION_TOKEN="${SCION_TOKEN}" GIT_ASKPASS="${ASKPASS}" GIT_TERMINAL_PROMPT=0 \
      git clone --depth 1 "${REMOTE}" "${TMPDIR}/apps" >/dev/null
    git -C "${TMPDIR}/apps" tag "${SCION_APPS_TAG}"
    SCION_TOKEN="${SCION_TOKEN}" GIT_ASKPASS="${ASKPASS}" GIT_TERMINAL_PROMPT=0 \
      git -C "${TMPDIR}/apps" push origin "refs/tags/${SCION_APPS_TAG}:refs/tags/${SCION_APPS_TAG}" >/dev/null
  fi
  curl -fsSL -K "${AUTH_CFG}" -X POST -H "Content-Type: application/json" \
    -d "{\"tag\":\"${SCION_APPS_TAG}\",\"title\":\"${SCION_APPS_TAG}\",\"notes\":\"AI App install scripts synced from csglite internal/apps/scripts/\",\"prerelease\":false}" \
    "${API}/releases" >/dev/null
elif [ "${STATUS}" != "200" ]; then
  echo "[ERROR] Unexpected HTTP status ${STATUS} checking ${SCION_APPS_REPO} release ${SCION_APPS_TAG}" >&2
  exit 1
fi

APPS_SCRIPTS=(
  claude-code-install.sh claude-code-install.ps1
  open-code-install.sh open-code-install.ps1
  open-code-review-install.sh open-code-review-install.ps1
  openclaw-install.sh openclaw-install.ps1
  codex-install.sh codex-install.ps1
  codex-app-install.sh codex-app-install.ps1
  zcode-install.sh zcode-install.ps1
)

for name in "${APPS_SCRIPTS[@]}"; do
  file="${SCRIPTS_DIR}/${name}"
  [ -f "${file}" ] || { echo "[ERROR] Missing ${file}" >&2; exit 1; }
  echo "[INFO] Uploading ${name} -> ${SCION_APPS_REPO} (${SCION_APPS_TAG})"
  curl -fsSL -K "${AUTH_CFG}" -X POST \
    -H "Content-Type: text/plain; charset=utf-8" \
    --data-binary "@${file}" \
    "${API}/releases/${SCION_APPS_TAG}/assets/${name}" >/dev/null
done

echo "[INFO] Synced ${#APPS_SCRIPTS[@]} AI App install scripts to ${PUBLIC_BASE_URL}/"
