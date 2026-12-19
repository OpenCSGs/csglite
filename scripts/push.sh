#!/bin/sh
# Upload csghub-lite release assets to GitHub and Scion
# Usage: scripts/push.sh [--scion-token TOKEN] [--tag TAG]
set -eu

# Optional: load SCION_TOKEN from gitignored local/secrets.env (repo root).
_REPO_ROOT="$(CDPATH='' cd "$(dirname "$0")/.." && pwd)"
if [ -z "${SCION_TOKEN:-}" ] && [ -f "${_REPO_ROOT}/local/secrets.env" ]; then
	# shellcheck source=/dev/null
	. "${_REPO_ROOT}/local/secrets.env"
fi

BINARY_NAME="csghub-lite"
GITHUB_REPO="OpenCSGs/csglite"
SCION_HOST="${SCION_HOST:-https://scion.opencsg.com}"
SCION_REPO="${SCION_REPO:-OpenCSG-Community/csglite}"
SCION_REMOTE_URL="${SCION_HOST%/}/${SCION_REPO}.git"
SCION_API_BASE="${SCION_HOST%/}/api/v1/repos/${SCION_REPO}/-"

info() { printf "\033[0;32m[INFO]\033[0m %s\n" "$1"; }
warn() { printf "\033[1;33m[WARN]\033[0m %s\n" "$1"; }
die()  { printf "\033[0;31m[ERROR]\033[0m %s\n" "$1" >&2; exit 1; }

usage() {
    cat <<'EOF'
Usage: scripts/push.sh [options]

Upload csghub-lite release assets to GitHub and Scion.

Options:
  --scion-token TOKEN    Scion access token (or set SCION_TOKEN env)
  --tag TAG              Release tag (default: auto-detect from git)
  --prerelease           Mark the release as prerelease (auto-detected if TAG contains '-')
  --skip-github          Skip GitHub upload
  --skip-scion           Skip Scion upload
  --skip-scion-git       Skip git push to Scion (only create/update release + upload assets)
  --skip-converter-check Skip checking bundled llama.cpp converter consistency
  --skip-build           Skip make package (reuse existing dist/)
  --notes-file FILE      Markdown release notes for newly created releases
  -h, --help             Show this help

Environment variables:
  SCION_TOKEN            Scion token with write/release access (optional: put in local/secrets.env)
  SCION_HOST             Scion base URL (default: https://scion.opencsg.com)
  SCION_REPO             Scion repository path (default: OpenCSG-Community/csglite)

Local file (gitignored):
  local/secrets.env      Sourced automatically when SCION_TOKEN is unset
EOF
}

SCION_TOKEN="${SCION_TOKEN:-}"
TAG=""
PRERELEASE=""
SKIP_GITHUB=0
SKIP_SCION=0
SKIP_SCION_GIT=0
SKIP_CONVERTER_CHECK=0
SKIP_BUILD=0
NOTES_FILE=""

while [ $# -gt 0 ]; do
    case "$1" in
        --scion-token)  SCION_TOKEN="$2"; shift 2 ;;
        --tag)          TAG="$2"; shift 2 ;;
        --prerelease)   PRERELEASE="true"; shift ;;
        --skip-github)  SKIP_GITHUB=1; shift ;;
        --skip-scion)   SKIP_SCION=1; shift ;;
        --skip-scion-git) SKIP_SCION_GIT=1; shift ;;
        --skip-converter-check) SKIP_CONVERTER_CHECK=1; shift ;;
        --skip-build)   SKIP_BUILD=1; shift ;;
        --notes-file)   NOTES_FILE="$2"; shift 2 ;;
        -h|--help)      usage; exit 0 ;;
        *)              die "Unknown option: $1" ;;
    esac
done

validate_notes_file() {
    [ -n "$NOTES_FILE" ] || die "Release notes are required for new releases. Pass --notes-file FILE."
    [ -f "$NOTES_FILE" ] || die "Release notes file not found: $NOTES_FILE"
    [ -s "$NOTES_FILE" ] || die "Release notes file is empty: $NOTES_FILE"
    if ! grep -Eq '^[-*] ' "$NOTES_FILE"; then
        die "Release notes must include explicit bullet points for user-facing changes."
    fi
}

asset_content_type() {
    case "$1" in
        *.tar.gz) printf '%s\n' "application/gzip" ;;
        *.zip)    printf '%s\n' "application/zip" ;;
        *.sh|*.ps1|*.txt) printf '%s\n' "text/plain; charset=utf-8" ;;
        *)        printf '%s\n' "application/octet-stream" ;;
    esac
}

if [ -z "$TAG" ]; then
    TAG="$(git describe --tags --exact-match 2>/dev/null || true)"
fi
if [ -z "$TAG" ]; then
    die "Current commit is not tagged. Use --tag TAG or: git tag vX.Y.Z"
fi

if [ -z "$PRERELEASE" ]; then
    case "$TAG" in
        *-*) PRERELEASE="true" ;;
        *)   PRERELEASE="false" ;;
    esac
fi

VERSION="${TAG#v}"
info "Release tag: ${TAG} (version: ${VERSION}, prerelease: ${PRERELEASE})"

if [ "$SKIP_CONVERTER_CHECK" -eq 0 ]; then
    info "Checking bundled llama.cpp converter consistency..."
    ./scripts/sync-llama-converter.sh --check
fi

# ---- Build & package ----
if [ "$SKIP_BUILD" -eq 0 ]; then
    info "Building and packaging..."
    make package
fi

# ---- Collect asset files ----
ASSETS=""
for platform in darwin-arm64 darwin-amd64 linux-amd64 linux-arm64; do
    f="dist/${BINARY_NAME}_${VERSION}_${platform}.tar.gz"
    [ -f "$f" ] || die "Asset not found: $f"
    ASSETS="$ASSETS $f"
done
f="dist/${BINARY_NAME}_${VERSION}_windows-amd64.zip"
[ -f "$f" ] || die "Asset not found: $f"
ASSETS="$ASSETS $f"
f="dist/checksums.txt"
[ -f "$f" ] || die "Asset not found: $f"
ASSETS="$ASSETS $f"

SCION_EXTRA_ASSETS=""
for script_path in scripts/install.sh scripts/install.ps1; do
    [ -f "$script_path" ] || die "Installer script not found: $script_path"
    SCION_EXTRA_ASSETS="$SCION_EXTRA_ASSETS $script_path"
done

info "Assets:${ASSETS}"

# ---- GitHub upload ----
if [ "$SKIP_GITHUB" -eq 0 ]; then
    info ""
    info "==> Uploading to GitHub..."
    command -v gh >/dev/null 2>&1 || die "gh CLI not found. Install: https://cli.github.com/"
    if gh release view "$TAG" >/dev/null 2>&1; then
        info "Uploading assets to existing GitHub release ${TAG}"
        if [ -n "$NOTES_FILE" ]; then
            validate_notes_file
            gh release edit "$TAG" --notes-file "$NOTES_FILE"
        fi
        gh release upload "$TAG" $ASSETS --clobber
    else
        info "Creating GitHub release ${TAG}"
        validate_notes_file
        if [ "$PRERELEASE" = "true" ]; then
            gh release create "$TAG" $ASSETS --title "$TAG" --notes-file "$NOTES_FILE" --prerelease
        else
            gh release create "$TAG" $ASSETS --title "$TAG" --notes-file "$NOTES_FILE"
        fi
    fi
    info "GitHub: https://github.com/${GITHUB_REPO}/releases/tag/${TAG}"
fi

# ---- Scion upload ----
if [ "$SKIP_SCION" -eq 0 ]; then
    [ -n "$SCION_TOKEN" ] || die "SCION_TOKEN required (set env SCION_TOKEN or put it in local/secrets.env)"
    command -v python3 >/dev/null 2>&1 || die "python3 is required to build Scion API payloads"

    # Scion is an internal/domestic host; bypass any external proxy loaded for GitHub.
    unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY all_proxy ALL_PROXY 2>/dev/null || true

    info ""
    info "==> Uploading to Scion (${SCION_REPO})..."

    # Store Authorization header in a mode-600 temp file so the token never appears in argv.
    _OLD_UMASK="$(umask)"
    umask 077
    _SCION_TMPDIR="$(mktemp -d)"
    _SCION_CURL_AUTH="${_SCION_TMPDIR}/curl-auth.cfg"
    _SCION_PAYLOAD="${_SCION_TMPDIR}/release-payload.json"
    _SCION_ASKPASS="${_SCION_TMPDIR}/scion-askpass.sh"
    trap 'rm -rf "${_SCION_TMPDIR}"' EXIT
    printf 'header = "Authorization: Bearer %s"\n' "${SCION_TOKEN}" > "${_SCION_CURL_AUTH}"
    chmod 600 "${_SCION_CURL_AUTH}"
    umask "${_OLD_UMASK}"

    if [ "$SKIP_SCION_GIT" -eq 0 ]; then
        cat > "${_SCION_ASKPASS}" <<'EOF'
#!/bin/sh
case "$1" in
  *Username*) printf '%s\n' "git" ;;
  *Password*) printf '%s\n' "${SCION_TOKEN}" ;;
esac
EOF
        chmod 700 "${_SCION_ASKPASS}"
        info "Pushing code and tag to Scion..."
        SCION_TOKEN="${SCION_TOKEN}" GIT_ASKPASS="${_SCION_ASKPASS}" GIT_TERMINAL_PROMPT=0 \
            git push "${SCION_REMOTE_URL}" HEAD:main || warn "Push main to Scion failed (continuing with tag/release)"
        if [ -n "$(SCION_TOKEN="${SCION_TOKEN}" GIT_ASKPASS="${_SCION_ASKPASS}" GIT_TERMINAL_PROMPT=0 \
            git ls-remote --tags "${SCION_REMOTE_URL}" "refs/tags/${TAG}")" ]; then
            info "Tag ${TAG} already exists on Scion."
        else
            SCION_TOKEN="${SCION_TOKEN}" GIT_ASKPASS="${_SCION_ASKPASS}" GIT_TERMINAL_PROMPT=0 \
                git push "${SCION_REMOTE_URL}" "refs/tags/${TAG}:refs/tags/${TAG}"
        fi
    fi

    # Build JSON payload safely with python3
    _build_release_json() {
        _include_tag="$1"
        python3 - "${TAG}" "${PRERELEASE}" "${NOTES_FILE}" "${_include_tag}" > "${_SCION_PAYLOAD}" <<'PY'
import json
import pathlib
import sys

tag = sys.argv[1]
prerelease = sys.argv[2] == "true"
notes_file = sys.argv[3]
include_tag = sys.argv[4] == "1"

payload = {
    "title": tag,
    "prerelease": prerelease,
}
if include_tag:
    payload["tag"] = tag
if notes_file:
    payload["notes"] = pathlib.Path(notes_file).read_text(encoding="utf-8")

json.dump(payload, sys.stdout, ensure_ascii=False)
PY
    }

    # Ensure Scion release exists (create or update)
    _RELEASE_STATUS="$(curl -sS -K "${_SCION_CURL_AUTH}" -o /dev/null -w '%{http_code}' \
        "${SCION_API_BASE}/releases/${TAG}")"
    if [ "${_RELEASE_STATUS}" = "404" ]; then
        info "Creating Scion release ${TAG}..."
        validate_notes_file
        _build_release_json 1
        curl -fsSL -K "${_SCION_CURL_AUTH}" \
            -X POST \
            -H "Content-Type: application/json" \
            --data-binary "@${_SCION_PAYLOAD}" \
            "${SCION_API_BASE}/releases" >/dev/null
    elif [ "${_RELEASE_STATUS}" = "200" ]; then
        if [ -n "$NOTES_FILE" ]; then
            info "Updating Scion release ${TAG}..."
            validate_notes_file
            _build_release_json 0
            curl -fsSL -K "${_SCION_CURL_AUTH}" \
                -X PATCH \
                -H "Content-Type: application/json" \
                --data-binary "@${_SCION_PAYLOAD}" \
                "${SCION_API_BASE}/releases/${TAG}" >/dev/null
        fi
    else
        die "Unexpected HTTP status ${_RELEASE_STATUS} checking Scion release ${TAG}"
    fi

    # Upload all release assets + install.sh / install.ps1 (Scion POST replaces same-named assets idempotently)
    for asset_file in $ASSETS $SCION_EXTRA_ASSETS; do
        filename="$(basename "$asset_file")"
        ctype="$(asset_content_type "$filename")"
        info "Uploading ${filename} to Scion..."
        curl -fSL --progress-bar -K "${_SCION_CURL_AUTH}" \
            -X POST \
            -H "Content-Type: ${ctype}" \
            --data-binary "@${asset_file}" \
            "${SCION_API_BASE}/releases/${TAG}/assets/${filename}" >/dev/null
        info "${filename} done"
    done

    rm -rf "${_SCION_TMPDIR}"
    trap - EXIT
    info "Scion: ${SCION_HOST%/}/${SCION_REPO}/releases/${TAG}"
fi

info ""
info "==> Release ${TAG} published successfully!"
