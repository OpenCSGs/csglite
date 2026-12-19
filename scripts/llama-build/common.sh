#!/usr/bin/env bash
# Shared helpers for Ubuntu 22.04 CUDA and ROCm llama.cpp mirror builds.
set -euo pipefail

LLAMA_BUILD_SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
LLAMA_BUILD_REPO_ROOT="$(cd "${LLAMA_BUILD_SCRIPT_DIR}/../.." && pwd)"
LLAMA_BUILD_WORK_DIR="${LLAMA_BUILD_WORK_DIR:-${LLAMA_BUILD_SCRIPT_DIR}/work}"
LLAMA_BUILD_OUT_DIR="${LLAMA_BUILD_OUT_DIR:-${LLAMA_BUILD_WORK_DIR}/out}"
LLAMA_BUILD_CUDA_IMAGE="${LLAMA_BUILD_CUDA_IMAGE:-nvidia/cuda:12.9.1-devel-ubuntu22.04}"
# Must stay on the same ROCm series and Ubuntu base as docker/rocm/Dockerfile's
# runtime image, otherwise the package cannot load there.
LLAMA_BUILD_ROCM_IMAGE="${LLAMA_BUILD_ROCM_IMAGE:-rocm/dev-ubuntu-22.04:7.2.2-complete}"
LLAMA_BUILD_ROCM_SERIES="${LLAMA_BUILD_ROCM_SERIES:-7.2}"
# Plain 22.04 userland, used to prove a package does not need GLIBC_2.38.
LLAMA_BUILD_UBUNTU_IMAGE="${LLAMA_BUILD_UBUNTU_IMAGE:-ubuntu:22.04}"
LLAMA_BUILD_SCION_HOST="${LLAMA_BUILD_SCION_HOST:-https://scion.opencsg.com}"
LLAMA_BUILD_SCION_REPO="${LLAMA_BUILD_SCION_REPO:-OpenCSG-Community/llama-cpp}"
LLAMA_BUILD_SCION_API="${LLAMA_BUILD_SCION_HOST%/}/api/v1/repos/${LLAMA_BUILD_SCION_REPO}/-"
LLAMA_BUILD_SCION_DL_BASE="${LLAMA_BUILD_SCION_HOST%/}/hub/v1/dl/${LLAMA_BUILD_SCION_REPO}/download"
LLAMA_BUILD_SCION_REMOTE="${LLAMA_BUILD_SCION_HOST%/}/${LLAMA_BUILD_SCION_REPO}.git"
# Scion Hub enforces a 20-asset ceiling per release.
LLAMA_BUILD_MAX_RELEASE_ASSETS=20

llama_build_tag() {
  printf '%s\n' "${LLAMA_TAG:-${1:-b11541}}"
}

llama_build_ensure_docker() {
  if ! docker info >/dev/null 2>&1; then
    echo "Docker engine is not running. Start Docker Desktop and wait until it is ready." >&2
    exit 1
  fi
}

llama_build_ensure_image() {
  local image="$1"
  local platform="$2"
  if docker image inspect --platform "${platform}" "${image}" >/dev/null 2>&1; then
    echo "Reusing local ${image} (${platform})"
    return 0
  fi
  echo "Pulling ${image} (${platform})..."
  docker pull --platform "${platform}" "${image}"
}

llama_build_ensure_cuda_image() {
  llama_build_ensure_image "${LLAMA_BUILD_CUDA_IMAGE}" "$1"
}

llama_build_ensure_rocm_image() {
  llama_build_ensure_image "${LLAMA_BUILD_ROCM_IMAGE}" "$1"
}

# amd64 builds run under QEMU on Apple Silicon. A CUDA build is merely slow
# there; a multi-target ROCm build is slow enough to be worth calling out.
llama_build_warn_emulated_amd64() {
  local platform="$1"
  if [ "${platform}" = "linux/amd64" ] && [ "$(uname -m)" = "arm64" ]; then
    echo "WARNING: building linux/amd64 on an arm64 host runs under QEMU emulation."
    echo "         Expect a very long build. Prefer an x86_64 Linux builder,"
    echo "         or narrow GPU_TARGETS to the gfx architectures you actually ship."
  fi
}

llama_build_clone_source() {
  local dest="$1"
  local tag="$2"
  if [ -d "${dest}/.git" ]; then
    return 0
  fi
  mkdir -p "$(dirname "${dest}")"
  # Guard the file check: under `set -e`, bash 3.2 aborts on `source` of a missing
  # file even with `|| true`.
  if [ -f "${HOME}/.myshrc" ]; then
    # shellcheck source=/dev/null
    source "${HOME}/.myshrc"
  fi
  git clone --depth 1 --branch "${tag}" https://github.com/ggml-org/llama.cpp.git "${dest}"
}

llama_build_load_scion_token() {
  unset https_proxy http_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy 2>/dev/null || true
  if [ -z "${SCION_TOKEN:-}" ] && [ -f "${LLAMA_BUILD_REPO_ROOT}/local/secrets.env" ]; then
    # shellcheck source=/dev/null
    . "${LLAMA_BUILD_REPO_ROOT}/local/secrets.env"
  fi
  if [ -z "${SCION_TOKEN:-}" ]; then
    echo "SCION_TOKEN is not set (expected in local/secrets.env)." >&2
    return 1
  fi
}

llama_build_content_type() {
  case "$1" in
    *.tar.gz) printf '%s\n' "application/gzip" ;;
    *.zip)    printf '%s\n' "application/zip" ;;
    *.txt)    printf '%s\n' "text/plain; charset=utf-8" ;;
    *)        printf '%s\n' "application/octet-stream" ;;
  esac
}

llama_build_ensure_scion_release() {
  local tag="$1"
  llama_build_load_scion_token
  (
    umask 077
    tmpdir="$(mktemp -d)"
    trap 'rm -rf "${tmpdir}"' EXIT
    auth_cfg="${tmpdir}/auth.cfg"
    printf 'header = "Authorization: Bearer %s"\n' "${SCION_TOKEN}" > "${auth_cfg}"
    chmod 600 "${auth_cfg}"

    status="$(curl -sS -K "${auth_cfg}" -o /dev/null -w '%{http_code}' \
      "${LLAMA_BUILD_SCION_API}/releases/${tag}")"
    if [ "${status}" = "200" ]; then
      exit 0
    fi
    if [ "${status}" != "404" ]; then
      echo "unexpected HTTP ${status} checking Scion release ${tag}" >&2
      exit 1
    fi

    askpass="${tmpdir}/askpass.sh"
    cat > "${askpass}" <<'EOF'
#!/bin/sh
case "$1" in
  *Username*) printf '%s\n' "git" ;;
  *Password*) printf '%s\n' "${SCION_TOKEN}" ;;
esac
EOF
    chmod 700 "${askpass}"

    if [ -z "$(SCION_TOKEN="${SCION_TOKEN}" GIT_ASKPASS="${askpass}" GIT_TERMINAL_PROMPT=0 \
      git ls-remote --tags "${LLAMA_BUILD_SCION_REMOTE}" "refs/tags/${tag}")" ]; then
      SCION_TOKEN="${SCION_TOKEN}" GIT_ASKPASS="${askpass}" GIT_TERMINAL_PROMPT=0 \
        git clone --depth 1 "${LLAMA_BUILD_SCION_REMOTE}" "${tmpdir}/repo" >/dev/null
      git -C "${tmpdir}/repo" tag "${tag}"
      SCION_TOKEN="${SCION_TOKEN}" GIT_ASKPASS="${askpass}" GIT_TERMINAL_PROMPT=0 \
        git -C "${tmpdir}/repo" push origin "refs/tags/${tag}:refs/tags/${tag}" >/dev/null
    fi

    curl -fsSL -K "${auth_cfg}" -X POST -H "Content-Type: application/json" \
      -d "{\"tag\":\"${tag}\",\"title\":\"${tag}\",\"notes\":\"Domestic mirror of llama.cpp ${tag} for CSGLite.\",\"prerelease\":false}" \
      "${LLAMA_BUILD_SCION_API}/releases" >/dev/null
  )
}

llama_build_upload_tarball() {
  local tag="$1"
  local tarball="$2"
  local name ctype
  name="$(basename "${tarball}")"
  ctype="$(llama_build_content_type "${name}")"
  llama_build_ensure_scion_release "${tag}"
  (
    umask 077
    tmpdir="$(mktemp -d)"
    trap 'rm -rf "${tmpdir}"' EXIT
    auth_cfg="${tmpdir}/auth.cfg"
    printf 'header = "Authorization: Bearer %s"\n' "${SCION_TOKEN}" > "${auth_cfg}"
    chmod 600 "${auth_cfg}"

    attempt=1
    max_attempts=5
    while :; do
      if curl -fsS -K "${auth_cfg}" -X POST \
        -o /dev/null -w "upload ${name}: HTTP %{http_code}\n" \
        -H "Content-Type: ${ctype}" \
        --data-binary "@${tarball}" \
        --max-time 600 \
        "${LLAMA_BUILD_SCION_API}/releases/${tag}/assets/${name}"; then
        break
      fi
      if [ "${attempt}" -ge "${max_attempts}" ]; then
        echo "upload ${name}: giving up after ${max_attempts} attempts." >&2
        exit 1
      fi
      echo "upload ${name}: attempt ${attempt} failed, retrying in $((attempt * 10))s." >&2
      sleep $((attempt * 10))
      attempt=$((attempt + 1))
    done
  )
  shasum -a 256 "${tarball}"
}

llama_build_update_manifest() {
  local tag="$1"
  llama_build_ensure_scion_release "${tag}"
  (
    umask 077
    tmpdir="$(mktemp -d)"
    trap 'rm -rf "${tmpdir}"' EXIT
    auth_cfg="${tmpdir}/auth.cfg"
    manifest_file="${tmpdir}/assets.txt"
    printf 'header = "Authorization: Bearer %s"\n' "${SCION_TOKEN}" > "${auth_cfg}"
    chmod 600 "${auth_cfg}"

    curl -fsSL -K "${auth_cfg}" "${LLAMA_BUILD_SCION_API}/releases/${tag}" | python3 - > "${manifest_file}" <<'PY'
import json, sys
data = json.load(sys.stdin)
rel = data.get("release", data)
names = sorted(
    a["name"]
    for a in rel.get("assets", [])
    if a.get("name") and a["name"] != "assets.txt"
)
if names:
    print("\n".join(names))
PY
    count="$(wc -l < "${manifest_file}" | tr -d ' ')"
    curl -fsSL -K "${auth_cfg}" -X POST \
      -H "Content-Type: text/plain; charset=utf-8" \
      --data-binary "@${manifest_file}" \
      "${LLAMA_BUILD_SCION_API}/releases/${tag}/assets/assets.txt" >/dev/null
    echo "updated ${LLAMA_BUILD_SCION_REPO} ${tag} assets.txt (${count} assets)"
  )
}
