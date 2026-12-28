#!/bin/sh
# csghub-lite install script
# Usage: curl -fsSL https://hub.opencsg.com/csghub-lite/install.sh | sh
# Internal: --engine-only installs or aligns llama-server only, without
# downloading or replacing csghub-lite. csghub-lite passes it at start-up to
# align the engine after replacing its own binary.
# Optional: --no-engine (or CSGHUB_LITE_NO_ENGINE=1) installs csghub-lite only
# and skips native llama-server / Maya installation (for Docker/container nodes
# such as GB10).
set -eu

REPO="${REPO:-OpenCSGs/csglite}"
INSTALL_DIR="${INSTALL_DIR:-}"
INSTALL_DIR_DEFAULT="/usr/local/bin"
BINARY_NAME="${BINARY_NAME:-csghub-lite}"
LLAMA_CPP_REPO="ggml-org/llama.cpp"
LLAMA_CPP_DEFAULT_TAG="${CSGHUB_LITE_LLAMA_CPP_TAG:-b11541}"
ENGINE_ONLY=""
NO_ENGINE="${CSGHUB_LITE_NO_ENGINE:-}"
# Internal: csghub-lite sets this when it aligns the inference engine in the
# background. Such a run has no terminal, so it must never escalate with sudo —
# sudo prompts on /dev/tty and would block the server for as long as the prompt
# stays open. Privileged steps are skipped and reported instead.
NONINTERACTIVE="${CSGHUB_LITE_NONINTERACTIVE:-0}"
INSTALL_PATH_PROFILE=""
INSTALL_PATH_DIR=""

GITHUB_API="https://api.github.com/repos"
SCION_HOST="${CSGHUB_LITE_SCION_HOST:-https://scion.opencsg.com}"
SCION_REPO="${CSGHUB_LITE_SCION_REPO:-OpenCSG-Community/csglite}"
SCION_DL_BASE="${SCION_HOST%/}/hub/v1/dl/${SCION_REPO}"
LLAMA_SCION_REPO="${CSGHUB_LITE_LLAMA_SCION_REPO:-OpenCSG-Community/llama-cpp}"
LLAMA_SCION_BASE_URL="${CSGHUB_LITE_LLAMA_SCION_BASE_URL:-${SCION_HOST%/}/hub/v1/dl/${LLAMA_SCION_REPO}/download}"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
CYAN='\033[0;36m'
BOLD='\033[1m'
NC='\033[0m'

info() { printf "${GREEN}[INFO]${NC} %s\n" "$1"; }
warn() { printf "${YELLOW}[WARN]${NC} %s\n" "$1"; }
error() { printf "${RED}[ERROR]${NC} %s\n" "$1" >&2; exit 1; }
step() { printf "${CYAN}[%s/%s]${NC} %s\n" "$1" "$2" "$3"; }

parse_args() {
    for _arg in "$@"; do
        case "$_arg" in
            --engine-only) ENGINE_ONLY=1 ;;
            --no-engine) NO_ENGINE=1 ;;
            *) error "Unknown option: ${_arg}" ;;
        esac
    done
    case "$NO_ENGINE" in
        1|true|TRUE|yes|YES|on|ON) NO_ENGINE=1 ;;
        ""|0|false|FALSE|no|NO|off|OFF) NO_ENGINE="" ;;
        *) error "Invalid CSGHUB_LITE_NO_ENGINE value: ${NO_ENGINE}" ;;
    esac
    if [ -n "$ENGINE_ONLY" ] && [ -n "$NO_ENGINE" ]; then
        error "--engine-only and --no-engine cannot be used together"
    fi
}

privileged_prefix() {
    if [ "$(id -u)" = "0" ]; then
        printf ""
    elif command -v sudo >/dev/null 2>&1; then
        printf "sudo "
    else
        printf ""
    fi
}

run_privileged() {
    if [ "$(id -u)" = "0" ]; then
        "$@"
    elif [ "$NONINTERACTIVE" = "1" ]; then
        error "This step requires root privileges, but this run cannot ask for them. Re-run the installer as root."
    elif command -v sudo >/dev/null 2>&1; then
        sudo "$@"
    else
        error "This step requires root privileges, but sudo is not available. Re-run as root or install sudo."
    fi
}

try_run_privileged() {
    if [ "$(id -u)" = "0" ]; then
        "$@"
    elif [ "$NONINTERACTIVE" = "1" ]; then
        return 1
    elif command -v sudo >/dev/null 2>&1; then
        sudo "$@"
    else
        return 1
    fi
}

detect_os() {
    case "$(uname -s)" in
        Linux)  echo "linux" ;;
        Darwin) echo "darwin" ;;
        MINGW*|MSYS*|CYGWIN*) echo "windows" ;;
        *) error "Unsupported operating system: $(uname -s)" ;;
    esac
}

detect_arch() {
    case "$(uname -m)" in
        x86_64|amd64)  echo "amd64" ;;
        aarch64|arm64) echo "arm64" ;;
        *) error "Unsupported architecture: $(uname -m)" ;;
    esac
}

detect_region() {
    _region="${CSGHUB_LITE_REGION:-}"
    if [ -n "$_region" ]; then echo "$_region"; return; fi
    _country="$(curl -fsSL --connect-timeout 3 --max-time 5 https://ipinfo.io/country 2>/dev/null | tr -d '[:space:]' || true)"
    if [ "$_country" = "CN" ]; then
        echo "CN"
    elif [ -n "$_country" ]; then
        echo "INTL"
    else
        echo "CN"
    fi
}

download() {
    if command -v curl >/dev/null 2>&1; then
        curl -fSL --connect-timeout 15 --retry 3 --retry-delay 5 -o "$2" "$1"
    elif command -v wget >/dev/null 2>&1; then
        wget --timeout=15 --tries=3 -O "$2" "$1"
    else
        error "curl or wget is required"
    fi
}

download_text() {
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --connect-timeout 10 --max-time 30 "$1"
    elif command -v wget >/dev/null 2>&1; then
        wget --timeout=10 -qO- "$1"
    else
        error "curl or wget is required"
    fi
}

# Try downloading a file from multiple URLs in order (first arg = destination)
try_download() {
    _td_dest="$1"; shift
    for _td_url in "$@"; do
        if download "$_td_url" "$_td_dest"; then
            return 0
        fi
    done
    return 1
}

# Try fetching text from multiple URLs in order
try_download_text() {
    for _tdt_url in "$@"; do
        _tdt_result="$(download_text "$_tdt_url" 2>/dev/null || true)"
        if [ -n "$_tdt_result" ]; then
            printf "%s\n" "$_tdt_result"
            return 0
        fi
    done
    return 1
}

# Region-aware file download: domestic mirror first for CN, GitHub first for INTL
region_download() {
    _rd_dest="$1"
    _rd_github="$2"
    _rd_mirror="$3"
    if [ "$REGION" = "CN" ]; then
        try_download "$_rd_dest" "$_rd_mirror" "$_rd_github"
    else
        try_download "$_rd_dest" "$_rd_github" "$_rd_mirror"
    fi
}

# Region-aware text download
region_download_text() {
    _rdt_github="$1"
    _rdt_mirror="$2"
    if [ "$REGION" = "CN" ]; then
        try_download_text "$_rdt_mirror" "$_rdt_github"
    else
        try_download_text "$_rdt_github" "$_rdt_mirror"
    fi
}

add_candidate() {
    _candidate="$1"
    [ -n "$_candidate" ] || return 0
    case " ${_candidates:-} " in
        *" ${_candidate} "*) return 0 ;;
    esac
    _candidates="${_candidates:+${_candidates} }${_candidate}"
}

extract_release_asset_names() {
    _pattern="$1"
    printf "%s\n" "${_llama_json:-}" | grep -Eo "$_pattern" | awk '!seen[$0]++'
}

add_release_candidates() {
    _pattern="$1"
    _matches="$(extract_release_asset_names "$_pattern" 2>/dev/null || true)"
    [ -n "$_matches" ] || return 0
    _old_ifs="$IFS"
    IFS='
'
    for _match in $_matches; do
        add_candidate "$_match"
    done
    IFS="$_old_ifs"
}

normalize_minor_version() {
    printf "%s\n" "$1" | sed -n 's/.*\([0-9][0-9]*\.[0-9][0-9]*\).*/\1/p' | sed -n '1p'
}

extract_rocm_minor_version() {
    _rocm_text="$1"
    _rocm_version="$(printf "%s\n" "$_rocm_text" | sed -n 's/.*HIP version:[[:space:]]*\([0-9][0-9]*\.[0-9][0-9]*\).*/\1/p' | sed -n '1p')"
    [ -n "$_rocm_version" ] || _rocm_version="$(printf "%s\n" "$_rocm_text" | sed -n 's/.*ROCm version:[[:space:]]*\([0-9][0-9]*\.[0-9][0-9]*\).*/\1/p' | sed -n '1p')"
    [ -n "$_rocm_version" ] || _rocm_version="$(printf "%s\n" "$_rocm_text" | sed -n 's@.*rocm-\([0-9][0-9]*\.[0-9][0-9]*\).*@\1@p' | sed -n '1p')"
    [ -n "$_rocm_version" ] || _rocm_version="$(normalize_minor_version "$_rocm_text")"
    printf "%s\n" "$_rocm_version"
}

detect_rocm_version() {
    _rocm_version="$(extract_rocm_minor_version "${CSGHUB_LITE_LLAMA_ROCM_VERSION:-}")"
    if [ -n "$_rocm_version" ]; then
        printf "%s\n" "$_rocm_version"
        return 0
    fi

    for _version_file in \
        /opt/rocm/.info/version \
        /opt/rocm/.info/version-dev \
        /opt/rocm-*/.info/version \
        /opt/rocm-*/.info/version-dev
    do
        [ -f "$_version_file" ] || continue
        _rocm_version="$(extract_rocm_minor_version "$(sed -n '1p' "$_version_file" 2>/dev/null || true)")"
        if [ -n "$_rocm_version" ]; then
            printf "%s\n" "$_rocm_version"
            return 0
        fi
    done

    if command -v hipcc >/dev/null 2>&1; then
        _hipcc_version="$(hipcc --version 2>/dev/null || true)"
        _rocm_version="$(extract_rocm_minor_version "$_hipcc_version")"
        if [ -n "$_rocm_version" ]; then
            printf "%s\n" "$_rocm_version"
            return 0
        fi
    fi

    return 1
}

has_rocm_runtime() {
    if command -v rocm-smi >/dev/null 2>&1; then
        _rocm_smi_out="$(rocm-smi 2>/dev/null || true)"
        if printf "%s\n" "$_rocm_smi_out" | grep -Eq '^[[:space:]]*[0-9]+[[:space:]]'; then
            return 0
        fi
    fi

    if command -v rocminfo >/dev/null 2>&1; then
        _rocminfo_out="$(rocminfo 2>/dev/null || true)"
        if printf "%s\n" "$_rocminfo_out" | grep -Eq 'gfx[0-9]+'; then
            return 0
        fi
    fi

    if command -v hipcc >/dev/null 2>&1 && [ -e /dev/kfd ]; then
        return 0
    fi

    return 1
}

cuda_package_suffix_from_asset() {
    _asset="$1"
    _deps="${2:-}"
    _version="$(printf "%s\n" "$_asset" | sed -n 's/.*ubuntu-cuda-\([0-9][0-9]*\)\(\.\([0-9][0-9]*\)\)\{0,1\}-.*/\1 \3/p' | sed -n '1p')"
    if [ -n "$_version" ]; then
        # shellcheck disable=SC2086
        set -- $_version
        printf "%s-%s\n" "$1" "${2:-0}"
        return 0
    fi

    _major="$(printf "%s\n" "$_deps" | sed -n 's/.*libcudart\.so\.\([0-9][0-9]*\).*/\1/p' | sed -n '1p')"
    [ -n "$_major" ] || _major="$(printf "%s\n" "$_deps" | sed -n 's/.*libcublas\.so\.\([0-9][0-9]*\).*/\1/p' | sed -n '1p')"
    if [ -n "$_major" ]; then
        printf "%s-0\n" "$_major"
        return 0
    fi
    return 1
}

ubuntu_cuda_repo_id() {
    _version_id=""
    if [ -r /etc/os-release ]; then
        _version_id="$(. /etc/os-release && printf "%s\n" "${VERSION_ID:-}")"
    fi
    case "$_version_id" in
        22.04|24.04) printf "ubuntu%s\n" "$(printf "%s\n" "$_version_id" | tr -d '.')" ;;
        *) return 1 ;;
    esac
}

nvidia_cuda_repo_arch() {
    case "$(uname -m)" in
        x86_64|amd64)  printf "x86_64\n" ;;
        aarch64|arm64) printf "sbsa\n" ;;
        *) return 1 ;;
    esac
}

install_nvidia_cuda_keyring() {
    _repo_id="$1"
    _repo_arch="$2"
    if dpkg -s cuda-keyring >/dev/null 2>&1; then
        return 0
    fi

    _keyring_tmp="$(mktemp)"
    _keyring_url="https://developer.download.nvidia.com/compute/cuda/repos/${_repo_id}/${_repo_arch}/cuda-keyring_1.1-1_all.deb"
    info "Installing NVIDIA CUDA APT keyring (${_repo_id}/${_repo_arch})..."
    if ! download "$_keyring_url" "$_keyring_tmp"; then
        rm -f "$_keyring_tmp"
        return 1
    fi
    if ! run_privileged dpkg -i "$_keyring_tmp"; then
        rm -f "$_keyring_tmp"
        return 1
    fi
    rm -f "$_keyring_tmp"
    return 0
}

try_install_cuda_libraries() {
    _cuda_pkg_suffix="$1"
    _repo_id="$(ubuntu_cuda_repo_id || true)"
    _repo_arch="$(nvidia_cuda_repo_arch || true)"
    if [ -z "$_repo_id" ] || [ -z "$_repo_arch" ]; then
        return 1
    fi
    if ! command -v apt-get >/dev/null 2>&1 || ! command -v dpkg >/dev/null 2>&1; then
        return 1
    fi

    install_nvidia_cuda_keyring "$_repo_id" "$_repo_arch" || return 1
    info "Installing NVIDIA CUDA runtime libraries (cuda-libraries-${_cuda_pkg_suffix})..."
    try_run_privileged apt-get update -qq >/dev/null 2>&1 || return 1
    try_run_privileged env DEBIAN_FRONTEND=noninteractive apt-get install -y "cuda-libraries-${_cuda_pkg_suffix}" >/dev/null 2>&1 || return 1
    if command -v ldconfig >/dev/null 2>&1; then
        try_run_privileged ldconfig >/dev/null 2>&1 || true
    fi
    return 0
}

ensure_cuda_runtime_for_llama() {
    _llama_dir="$1"
    _llama_asset="$2"
    case "$_llama_asset" in
        *ubuntu-cuda*) ;;
        *) return 0 ;;
    esac
    if ! command -v nvidia-smi >/dev/null 2>&1; then
        return 0
    fi

    _cuda_backend="${_llama_dir}/libggml-cuda.so"
    if [ ! -f "$_cuda_backend" ]; then
        warn "CUDA llama.cpp package installed, but ${_cuda_backend} is missing."
        return 0
    fi
    if ! command -v ldd >/dev/null 2>&1; then
        return 0
    fi

    _cuda_deps="$(env LD_LIBRARY_PATH="${_llama_dir}${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}" ldd "$_cuda_backend" 2>/dev/null || true)"
    _missing_cuda_deps="$(printf "%s\n" "$_cuda_deps" | grep -E 'lib(cudart|cublas).*not found' || true)"
    if [ -z "$_missing_cuda_deps" ]; then
        info "CUDA runtime libraries for llama.cpp are available."
        return 0
    fi

    warn "CUDA llama.cpp package needs additional NVIDIA runtime libraries:"
    printf "%s\n" "$_missing_cuda_deps" | while IFS= read -r _missing; do
        [ -n "$_missing" ] && warn "  ${_missing}"
    done

    _auto_cuda="${CSGHUB_LITE_AUTO_INSTALL_CUDA_LIBS:-1}"
    _cuda_pkg_suffix="$(cuda_package_suffix_from_asset "$_llama_asset" "$_cuda_deps" || true)"
    if [ "$_auto_cuda" != "1" ] || [ -z "$_cuda_pkg_suffix" ]; then
        warn "Install NVIDIA CUDA runtime libraries manually, then restart csghub-lite."
        return 0
    fi

    if try_install_cuda_libraries "$_cuda_pkg_suffix"; then
        _cuda_deps="$(env LD_LIBRARY_PATH="${_llama_dir}${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}" ldd "$_cuda_backend" 2>/dev/null || true)"
        _missing_cuda_deps="$(printf "%s\n" "$_cuda_deps" | grep -E 'lib(cudart|cublas).*not found' || true)"
        if [ -z "$_missing_cuda_deps" ]; then
            info "NVIDIA CUDA runtime libraries installed successfully."
            return 0
        fi
    fi

    warn "Could not install CUDA runtime libraries automatically."
    warn "Try manually: apt-get install cuda-libraries-${_cuda_pkg_suffix}"
}

path_contains_dir() {
    _target="$1"
    _old_ifs="$IFS"
    IFS=':'
    for _entry in $PATH; do
        if [ "$_entry" = "$_target" ]; then
            IFS="$_old_ifs"
            return 0
        fi
    done
    IFS="$_old_ifs"
    return 1
}

nearest_existing_parent_writable() {
    _dir="$1"
    while [ ! -e "$_dir" ]; do
        _next="$(dirname "$_dir")"
        if [ "$_next" = "$_dir" ]; then
            return 1
        fi
        _dir="$_next"
    done
    [ -d "$_dir" ] && [ -w "$_dir" ]
}

dir_is_writable_or_creatable() {
    _dir="$1"
    if [ -d "$_dir" ]; then
        [ -w "$_dir" ]
        return
    fi
    nearest_existing_parent_writable "$_dir"
}

ensure_dir_exists() {
    _dir="$1"
    [ -d "$_dir" ] || mkdir -p "$_dir"
}

shell_profile_file() {
    _home="${HOME:-}"
    if [ -z "$_home" ]; then
        return 1
    fi
    case "$(basename "${SHELL:-}")" in
        zsh)  printf '%s\n' "${_home}/.zprofile" ;;
        bash) printf '%s\n' "${_home}/.bash_profile" ;;
        *)    printf '%s\n' "${_home}/.profile" ;;
    esac
}

shell_path_expr() {
    case "$1" in
        "${HOME}/bin") printf '%s\n' '$HOME/bin' ;;
        "${HOME}/.local/bin") printf '%s\n' '$HOME/.local/bin' ;;
        *) printf '%s\n' "$1" ;;
    esac
}

ensure_future_shell_path() {
    _path_dir="$1"
    if path_contains_dir "$_path_dir"; then
        return 0
    fi
    _profile="$(shell_profile_file || true)"
    if [ -z "$_profile" ]; then
        return 1
    fi
    _expr="$(shell_path_expr "$_path_dir")"
    _line="case \":\$PATH:\" in *\":${_expr}:\"*) ;; *) export PATH=\"${_expr}:\$PATH\" ;; esac"
    ensure_dir_exists "$(dirname "$_profile")"
    [ -f "$_profile" ] || : > "$_profile"
    if ! grep -F "$_line" "$_profile" >/dev/null 2>&1; then
        printf '\n%s\n' "$_line" >> "$_profile"
    fi
    INSTALL_PATH_PROFILE="$_profile"
    INSTALL_PATH_DIR="$_path_dir"
    return 0
}

resolve_darwin_install_dir() {
    _existing_bin="$1"
    _home_bin="${HOME}/bin"
    _local_bin="${HOME}/.local/bin"
    _brew_bin=""

    if [ -n "$_existing_bin" ]; then
        _existing_dir="$(dirname "$_existing_bin")"
        if dir_is_writable_or_creatable "$_existing_dir"; then
            ensure_dir_exists "$_existing_dir"
            INSTALL_DIR="$_existing_dir"
            return 0
        fi
    fi

    if command -v brew >/dev/null 2>&1; then
        _brew_bin="$(dirname "$(command -v brew)")"
    fi

    _old_ifs="$IFS"
    IFS=':'
    for _entry in $PATH; do
        [ -n "$_entry" ] || continue
        _supported=false
        case "$_entry" in
            "$_home_bin"|"$_local_bin"|"/opt/homebrew/bin"|"/usr/local/bin")
                _supported=true
                ;;
        esac
        if [ "$_supported" = false ] && [ -n "$_brew_bin" ] && [ "$_entry" = "$_brew_bin" ]; then
            _supported=true
        fi
        if [ "$_supported" = true ] && dir_is_writable_or_creatable "$_entry"; then
            ensure_dir_exists "$_entry"
            IFS="$_old_ifs"
            INSTALL_DIR="$_entry"
            return 0
        fi
    done
    IFS="$_old_ifs"

    if dir_is_writable_or_creatable "$_home_bin"; then
        ensure_dir_exists "$_home_bin"
        ensure_future_shell_path "$_home_bin" || true
        INSTALL_DIR="$_home_bin"
        return 0
    fi

    error "Could not find a writable install directory on macOS. Set INSTALL_DIR manually."
}

resolve_install_dir() {
    _existing_bin="$1"
    if [ -n "$INSTALL_DIR" ]; then
        ensure_dir_exists "$INSTALL_DIR"
        return
    fi
    if [ "$OS" = "darwin" ]; then
        resolve_darwin_install_dir "$_existing_bin"
        return
    fi
    if [ -n "$_existing_bin" ]; then
        INSTALL_DIR="$(dirname "$_existing_bin")"
    else
        INSTALL_DIR="${INSTALL_DIR_DEFAULT}"
    fi
}

cleanup_previous_binary() {
    _old_bin="$1"
    _new_bin="$2"
    if [ -z "$_old_bin" ] || [ "$_old_bin" = "$_new_bin" ] || [ ! -f "$_old_bin" ]; then
        return 0
    fi
    if [ -w "$_old_bin" ] || [ -w "$(dirname "$_old_bin")" ]; then
        rm -f "$_old_bin"
        info "Removed previous installation at ${_old_bin}"
        return 0
    fi
    warn "Previous installation remains at ${_old_bin}"
    warn "Remove it later if you no longer need it: $(privileged_prefix)rm -f ${_old_bin}"
}

get_latest_version_scion() {
    _scion_raw="$(try_download_text "${SCION_DL_BASE}/latest" 2>/dev/null || true)"
    _scion_tag="$(printf "%s\n" "$_scion_raw" | tr -d '\r' | sed -n '1s/^[[:space:]]*//;1s/[[:space:]]*$//p')"
    if printf "%s\n" "$_scion_tag" | grep -Eq '^v?[0-9]+\.[0-9]+\.[0-9]+'; then
        case "$_scion_tag" in
            v*) printf "%s\n" "$_scion_tag" ;;
            *)  printf "v%s\n" "$_scion_tag" ;;
        esac
        return 0
    fi
    return 1
}

get_latest_version_github() {
    _gh_url="${GITHUB_API}/${REPO}/releases/latest"
    _json="$(try_download_text "$_gh_url" 2>/dev/null || true)"
    if [ -n "$_json" ]; then
        _tag="$(printf "%s\n" "$_json" | grep '"tag_name"' | sed -E 's/.*"tag_name": *"([^"]+)".*/\1/' | head -1)"
        if [ -n "$_tag" ]; then
            printf "%s\n" "$_tag"
            return 0
        fi
    fi
    return 1
}

get_latest_version() {
    if [ "$REGION" = "CN" ]; then
        get_latest_version_scion && return 0
        get_latest_version_github && return 0
    else
        get_latest_version_github && return 0
        get_latest_version_scion && return 0
    fi
    return 1
}

install_llama_server() {
    _existing_llama="$(command -v llama-server 2>/dev/null || true)"
    if [ -n "$_existing_llama" ]; then
        info "llama-server found at ${_existing_llama}"
    else
        warn "llama-server not found. It is required for model inference."
    fi

    _auto="${CSGHUB_LITE_AUTO_INSTALL_LLAMA_SERVER:-1}"
    if [ "$_auto" != "1" ]; then
        warn "Auto-install disabled (CSGHUB_LITE_AUTO_INSTALL_LLAMA_SERVER=${_auto})."
        return
    fi

    _custom="${CSGHUB_LITE_LLAMA_CPP_INSTALL_CMD:-}"
    if [ -n "$_custom" ]; then
        info "Installing llama.cpp via custom command..."
        if sh -c "$_custom" >/dev/null 2>&1 && command -v llama-server >/dev/null 2>&1; then
            info "llama-server installed successfully."
            return
        fi
        warn "Custom install command failed."
    fi

    OS="$(detect_os)"
    ARCH="$(detect_arch)"

    _llama_tag="${LLAMA_CPP_DEFAULT_TAG}"
    _scion_manifest_url="${LLAMA_SCION_BASE_URL%/}/${_llama_tag}/assets.txt"
    # Only our own Scion mirror manifest may feed the ROCm series scan below.
    # Upstream publishes its Linux ROCm assets from ubuntu-24.04 (they need
    # GLIBC_2.38 and die on the 22.04 hosts this installer targets), so reading
    # GitHub metadata here is how a 24.04 build once reached a 22.04 host.
    _llama_json="$(try_download_text "$_scion_manifest_url" 2>/dev/null || true)"
    if [ -z "$_llama_json" ]; then
        warn "Failed to query llama.cpp mirror manifest for ${_llama_tag}; continuing with the pinned tag."
    fi

    # Compare local and remote versions to skip unnecessary downloads.
    # llama-server --version prints: "version: <n> (<hash>)" (stderr). Release tags: "b<n>".
    # Upstream sets <n> from git rev-list --count at build time; shallow clones often get n=1,
    # which must not be compared to official b-tags (would falsely show "from b1").
    # Linux does not load co-located .so from the binary directory by default; without
    # patchelf $ORIGIN, --version fails and we must not treat that as "unknown version"
    # (would re-download every install).
    if [ -n "$_existing_llama" ]; then
        _llama_bin_dir="$(dirname "$_existing_llama")"
        case "$OS" in
            linux)
                _llama_ver_out="$(env LD_LIBRARY_PATH="${_llama_bin_dir}${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}" "$_existing_llama" --version 2>&1 || true)"
                ;;
            darwin)
                _llama_ver_out="$(env DYLD_LIBRARY_PATH="${_llama_bin_dir}${DYLD_LIBRARY_PATH:+:${DYLD_LIBRARY_PATH}}" "$_existing_llama" --version 2>&1 || true)"
                ;;
            *)
                _llama_ver_out="$("$_existing_llama" --version 2>&1 || true)"
                ;;
        esac
        # Prefer the real footer line (after CUDA/backend init), not a stray "version:" elsewhere.
        # b11541 and later print "version: <semver>-dev (build <n>, commit <hash>)";
        # older releases print "version: <n> (<hash>)". Both carry the build id in
        # the parenthesised group, so only read it from there. A bare
        # "version: <semver>" line has no build id and must not leak a version
        # digit (that made the id non-comparable and every run re-download).
        _local_build="$(printf "%s\n" "$_llama_ver_out" | grep -E '^version: ' | tail -1 | sed -n -E 's/.*\(build ([0-9]+).*/\1/p')"
        if [ -z "$_local_build" ]; then
            _local_build="$(printf "%s\n" "$_llama_ver_out" | grep -E '^version: [0-9]+ \(' | tail -1 | sed -n -E 's/^version: *([0-9]+) \(.*/\1/p')"
        fi
        _remote_build="${_llama_tag#b}"
        # Ignore tiny local ids when release is large (shallow clone / non-official build id).
        if [ -n "$_local_build" ] && [ -n "$_remote_build" ]; then
            if [ "$_local_build" -le 100 ] 2>/dev/null && [ "$_remote_build" -ge 2000 ] 2>/dev/null; then
                info "Ignoring local llama-server build id ${_local_build} (not comparable to official ${_llama_tag}; often from shallow git clone)."
                _local_build=""
            fi
        fi
        if [ -n "$_local_build" ] && [ "$_local_build" = "$_remote_build" ]; then
            info "llama-server is already up to date (${_llama_tag})."
            return
        fi
        if [ -n "$_local_build" ]; then
            info "Upgrading llama-server from b${_local_build} to ${_llama_tag}..."
        else
            info "Upgrading llama-server to ${_llama_tag}..."
        fi
    fi

    info "Downloading llama.cpp ${_llama_tag} for ${OS}/${ARCH}..."

    # Build ordered list of candidate asset names (best match first)
    _candidates=""
    case "$OS" in
        darwin)
            case "$ARCH" in
                amd64) add_candidate "llama-${_llama_tag}-bin-macos-x64.tar.gz" ;;
                arm64) add_candidate "llama-${_llama_tag}-bin-macos-arm64.tar.gz" ;;
            esac ;;
        linux)
            case "$ARCH" in
                amd64) _arch_token="x64" ;;
                arm64) _arch_token="arm64" ;;
            esac
            if [ -n "${_arch_token:-}" ]; then
                if command -v nvidia-smi >/dev/null 2>&1; then
                    info "NVIDIA GPU detected, trying CUDA build first."
                    # Deliberately no metadata scan for versioned Linux CUDA
                    # names: upstream has published them since b11541 but builds
                    # that job on Ubuntu 24.04, so they need GLIBC_2.38 and die on
                    # the 22.04 hosts this installer targets, and nothing here
                    # verifies the binary afterwards. The local 22.04 mirror
                    # (scripts/llama-build/) is the only Linux CUDA source to trust.
                    add_candidate "llama-${_llama_tag}-bin-ubuntu-cuda-${_arch_token}.tar.gz"
                    # Legacy alias of the pre-b9158 local mirrors (b8429 and
                    # earlier). Harmless for current tags, which publish no such
                    # asset, but kept so an old pinned tag still resolves.
                    add_candidate "llama-${_llama_tag}-bin-ubuntu-cuda-12.4-${_arch_token}.tar.gz"
                    add_candidate "llama-${_llama_tag}-bin-ubuntu-vulkan-${_arch_token}.tar.gz"
                    add_candidate "llama-${_llama_tag}-bin-ubuntu-${_arch_token}.tar.gz"
                elif [ "$_arch_token" = "x64" ] && has_rocm_runtime; then
                    _rocm_version="$(detect_rocm_version || true)"
                    if [ -n "$_rocm_version" ]; then
                        info "ROCm runtime detected (${_rocm_version}), trying ROCm build first."
                        add_candidate "llama-${_llama_tag}-bin-ubuntu-rocm-${_rocm_version}-${_arch_token}.tar.gz"
                    else
                        info "ROCm runtime detected, trying published ROCm builds first."
                    fi
                    # Unlike CUDA, the series is part of our ROCm asset name, so a
                    # fixed-name candidate cannot cover it. Scan only our own
                    # Scion mirror manifest (see the fetch above); upstream's
                    # 24.04 ROCm builds must never become candidates.
                    add_release_candidates "llama-${_llama_tag}-bin-ubuntu-rocm-[0-9]+\\.[0-9]+-${_arch_token}\\.tar\\.gz"
                    add_candidate "llama-${_llama_tag}-bin-ubuntu-vulkan-${_arch_token}.tar.gz"
                    add_candidate "llama-${_llama_tag}-bin-ubuntu-${_arch_token}.tar.gz"
                else
                    add_candidate "llama-${_llama_tag}-bin-ubuntu-${_arch_token}.tar.gz"
                fi
            fi ;;
    esac
    if [ -z "$_candidates" ]; then
        warn "No compatible llama.cpp asset for ${OS}/${ARCH} at ${_llama_tag}."
        warn "Install manually from: https://github.com/${LLAMA_CPP_REPO}/releases/tag/${_llama_tag}"
        return
    fi

    _tmpdir="$(mktemp -d)"
    _downloaded=false
    _llama_asset=""
    for _candidate in $_candidates; do
        _github_dl="https://github.com/${LLAMA_CPP_REPO}/releases/download/${_llama_tag}/${_candidate}"
        _mirror_dl="${LLAMA_SCION_BASE_URL%/}/${_llama_tag}/${_candidate}"
        _archive="${_tmpdir}/${_candidate}"
        if region_download "$_archive" "$_github_dl" "$_mirror_dl"; then
            _llama_asset="$_candidate"
            _downloaded=true
            break
        fi
        warn "Asset ${_candidate} not available, trying next option..."
    done
    if [ "$_downloaded" = false ]; then
        warn "Failed to download llama.cpp ${_llama_tag}."
        warn "Install manually from: https://github.com/${LLAMA_CPP_REPO}/releases/tag/${_llama_tag}"
        rm -rf "$_tmpdir"
        return
    fi
    info "Downloaded ${_llama_asset}"

    tar xzf "$_archive" -C "$_tmpdir"
    _llama_bin="$(find "$_tmpdir" -name "llama-server" -type f | head -1)"
    if [ -z "$_llama_bin" ]; then
        warn "llama-server not found in archive."
        rm -rf "$_tmpdir"
        return
    fi
    chmod +x "$_llama_bin"

    _llama_dir="${CSGHUB_LITE_LLAMA_SERVER_INSTALL_DIR:-}"
    if [ -z "$_llama_dir" ]; then
        if [ "$OS" = "darwin" ] && [ -n "${INSTALL_DIR:-}" ]; then
            _llama_dir="${INSTALL_DIR}"
        elif [ -n "$_existing_llama" ]; then
            _llama_dir="$(dirname "$_existing_llama")"
        elif command -v csghub-lite >/dev/null 2>&1; then
            _llama_dir="$(dirname "$(command -v csghub-lite)")"
        else
            _llama_dir="${INSTALL_DIR_DEFAULT}"
        fi
    fi
    mkdir -p "$_llama_dir"

    # Install shared libraries from the entire extract tree (tarballs may put libs under lib/
    # next to bin/llama-server; only searching dirname(llama-server) misses them).
    # Preserve symlinks like libmtmd.0.dylib -> libmtmd.0.0.8429.dylib; the loader resolves
    # @rpath against those compatibility names, not just the versioned payload files.
    if [ -w "$_llama_dir" ]; then
        find "$_tmpdir" \( -type f -o -type l \) \( -name "*.dylib" -o -name "*.so" -o -name "*.so.*" \) | while read -r _lib; do
            # mv may follow an existing destination symlink instead of replacing
            # it, leaving compatibility links pinned to the previous release.
            # Remove only the exact incoming basename before installing it.
            rm -f "${_llama_dir}/$(basename "$_lib")"
            mv "$_lib" "$_llama_dir/"
        done
        mv "$_llama_bin" "$_llama_dir/"
    else
        info "Requires root privileges to install llama-server."
        find "$_tmpdir" \( -type f -o -type l \) \( -name "*.dylib" -o -name "*.so" -o -name "*.so.*" \) | while read -r _lib; do
            run_privileged rm -f "${_llama_dir}/$(basename "$_lib")"
            run_privileged mv "$_lib" "$_llama_dir/"
        done
        run_privileged mv "$_llama_bin" "$_llama_dir/"
    fi

    # Fix @rpath on macOS so llama-server can find co-located dylibs
    if [ "$OS" = "darwin" ] && command -v install_name_tool >/dev/null 2>&1; then
        _llama_installed="${_llama_dir}/llama-server"
        if [ -f "$_llama_installed" ]; then
            # Add @executable_path to rpath (ignore error if already present)
            if [ -w "$_llama_installed" ]; then
                install_name_tool -add_rpath @executable_path "$_llama_installed" 2>/dev/null || true
            else
                try_run_privileged install_name_tool -add_rpath @executable_path "$_llama_installed" 2>/dev/null || true
            fi
        fi
    fi

    # Linux: default dynamic linker does not search the executable directory.
    # Prefer patchelf $ORIGIN so `llama-server --version` works without LD_LIBRARY_PATH.
    if [ "$OS" = "linux" ]; then
        _llama_installed="${_llama_dir}/llama-server"
        ensure_cuda_runtime_for_llama "$_llama_dir" "$_llama_asset"
        if [ -f "$_llama_installed" ] && ! command -v patchelf >/dev/null 2>&1; then
            if [ "${CSGHUB_LITE_AUTO_INSTALL_PATCHELF:-1}" = "1" ]; then
                if command -v apt-get >/dev/null 2>&1; then
                    info "Installing patchelf (apt) so llama-server can load co-located .so..."
                    try_run_privileged apt-get update -qq >/dev/null 2>&1 && try_run_privileged apt-get install -y patchelf >/dev/null 2>&1 || true
                elif command -v dnf >/dev/null 2>&1; then
                    info "Installing patchelf (dnf) so llama-server can load co-located .so..."
                    try_run_privileged dnf install -y patchelf >/dev/null 2>&1 || true
                elif command -v yum >/dev/null 2>&1; then
                    info "Installing patchelf (yum) so llama-server can load co-located .so..."
                    try_run_privileged yum install -y patchelf >/dev/null 2>&1 || true
                fi
            fi
        fi
        if [ -f "$_llama_installed" ] && command -v patchelf >/dev/null 2>&1; then
            if [ -w "$_llama_installed" ]; then
                patchelf --set-rpath '$ORIGIN' "$_llama_installed" 2>/dev/null || true
            else
                try_run_privileged patchelf --set-rpath '$ORIGIN' "$_llama_installed" 2>/dev/null || true
            fi
            info "patchelf: llama-server uses RUNPATH \$ORIGIN (co-located .so)."
        elif [ -f "$_llama_installed" ]; then
            info "To run llama-server directly, set: export LD_LIBRARY_PATH=\"${_llama_dir}:\${LD_LIBRARY_PATH}\""
            info "(csghub-lite sets this automatically when starting inference.)"
            info "Or install patchelf: apt install patchelf / dnf install patchelf — then re-run this installer."
        fi
    fi

    rm -rf "$_tmpdir"
    info "llama-server installed successfully."
}

check_python_optional() {
    # Python is optional — only needed for rare/unsupported architectures.
    # The built-in Go converter handles 160+ architectures natively.
    _python=""
    for _name in python3 python; do
        if command -v "$_name" >/dev/null 2>&1; then
            _ver="$("$_name" -c 'import sys; print(sys.version_info.major)' 2>/dev/null || echo "0")"
            if [ "$_ver" = "3" ]; then
                _python="$_name"
                break
            fi
        fi
    done

    if [ -n "$_python" ]; then
        info "Python 3 found (optional): $(${_python} --version 2>&1)"
    else
        info "Python 3 not found (optional — not required for most models)."
    fi
}

# cli_service_pids lists the PIDs of running processes named $1, leaving out
# desktop sidecars ("serve --desktop"). The CSGLite desktop app owns and
# respawns its own csghub-lite backend, so the installer must neither treat it
# as the CLI service nor kill it.
cli_service_pids() {
    _proc_name="$1"
    if ! command -v pgrep >/dev/null 2>&1; then
        return 0
    fi
    for _pid in $(pgrep -x "$_proc_name" 2>/dev/null); do
        case " $(ps -o args= -p "$_pid" 2>/dev/null) " in
            *" --desktop "*|*" --desktop="*) ;;
            *) printf '%s\n' "$_pid" ;;
        esac
    done
}

has_running_named_processes() {
    [ -n "$(cli_service_pids "$1")" ]
}

force_stop_named_processes() {
    _proc_name="$1"
    _pids="$(cli_service_pids "$_proc_name")"
    if [ -z "$_pids" ]; then
        return 0
    fi
    # shellcheck disable=SC2086
    kill $_pids 2>/dev/null || true
    sleep 1
    _pids="$(cli_service_pids "$_proc_name")"
    if [ -n "$_pids" ]; then
        # shellcheck disable=SC2086
        kill -9 $_pids 2>/dev/null || true
        sleep 1
    fi
    ! has_running_named_processes "$_proc_name"
}

check_existing() {
    _existing="$(command -v "$BINARY_NAME" 2>/dev/null || true)"
    if [ -z "$_existing" ]; then
        return 0
    fi

    _old_ver="$("$_existing" --version 2>/dev/null | head -1 || echo "unknown")"

    printf "\n"
    warn "Existing installation detected:"
    printf "  ${BOLD}Binary:${NC}  %s\n" "$_existing"
    printf "  ${BOLD}Version:${NC} %s\n" "$_old_ver"

    _has_running=false
    if has_running_named_processes "$BINARY_NAME"; then
        _has_running=true
        warn "Running ${BINARY_NAME} process(es) detected."
    fi

    if [ "${CSGHUB_LITE_FORCE:-}" = "1" ]; then
        if [ "$_has_running" = true ]; then
            info "Force mode: stopping running processes..."
            force_stop_named_processes "$BINARY_NAME" || true
        fi
        return 0
    fi

    printf "\n"
    if [ "$_has_running" = true ]; then
        printf "${YELLOW}Stop running instances and replace with the new version? [y/N] ${NC}"
    else
        printf "${YELLOW}Replace the existing installation? [y/N] ${NC}"
    fi

    _answer=""
    if [ -t 0 ]; then
        read -r _answer
    elif [ -e /dev/tty ]; then
        read -r _answer < /dev/tty
    else
        printf "\n"
        info "Non-interactive mode: proceeding with replacement."
        _answer="y"
    fi

    case "$_answer" in
        [yY]|[yY][eE][sS])
            if [ "$_has_running" = true ]; then
                info "Stopping running processes..."
                force_stop_named_processes "$BINARY_NAME" || true
            fi
            ;;
        *)
            printf "\n"
            info "Installation cancelled."
            exit 0
            ;;
    esac
    printf "\n"
}

restart_running_csghub_lite_server() {
    _server_bin="$1"
    if ! "$_server_bin" ps >/dev/null 2>&1 && ! has_running_named_processes "$BINARY_NAME"; then
        return 1
    fi

    info "Existing csghub-lite service detected. Restarting it to load the new version..."
    if "$_server_bin" stop >/dev/null 2>&1; then
        sleep 1
        if ! "$_server_bin" ps >/dev/null 2>&1 && ! has_running_named_processes "$BINARY_NAME"; then
            return 0
        fi
    fi

    warn "Graceful stop did not complete; forcing running ${BINARY_NAME} processes to exit..."
    force_stop_named_processes "$BINARY_NAME" || true
    if "$_server_bin" ps >/dev/null 2>&1 || has_running_named_processes "$BINARY_NAME"; then
        warn "Could not stop the existing csghub-lite service automatically."
        warn "Restart it manually to use the new binary: ${_server_bin} stop && ${_server_bin} start"
        SERVER_START_STATUS="stale"
        return 1
    fi
    return 0
}

# apply_cluster_secret persists CSGHUB_LITE_CLUSTER_SECRET (and the optional
# CSGHUB_LITE_CLUSTER_NAME) into config.json so machines installed with the
# same secret form one LAN compute cluster automatically, however the service
# is started later.
apply_cluster_secret() {
    _server_bin="$1"
    if [ -z "${CSGHUB_LITE_CLUSTER_SECRET:-}" ]; then
        return 0
    fi
    if "$_server_bin" config set cluster_secret "$CSGHUB_LITE_CLUSTER_SECRET" >/dev/null 2>&1; then
        info "Cluster secret saved; this machine will join the cluster of every machine installed with the same secret."
    else
        warn "Could not save the cluster secret. Run: ${_server_bin} config set cluster_secret <secret>"
    fi
    if [ -n "${CSGHUB_LITE_CLUSTER_NAME:-}" ]; then
        "$_server_bin" config set cluster_name "$CSGHUB_LITE_CLUSTER_NAME" >/dev/null 2>&1 || true
    fi
}

start_csghub_lite_server() {
    _server_bin="$1"
    _restarted=false
    apply_cluster_secret "$_server_bin"
    if restart_running_csghub_lite_server "$_server_bin"; then
        _restarted=true
    elif [ "${SERVER_START_STATUS:-}" = "stale" ]; then
        return 0
    fi

    if command -v nohup >/dev/null 2>&1; then
        nohup "$_server_bin" serve >/dev/null 2>&1 &
    else
        "$_server_bin" serve >/dev/null 2>&1 &
    fi

    sleep 1
    if "$_server_bin" ps >/dev/null 2>&1; then
        if [ "$_restarted" = true ]; then
            info "Restarted csghub-lite server in background."
            SERVER_START_STATUS="restarted"
        else
            info "Started csghub-lite server in background."
            SERVER_START_STATUS="started"
        fi
    else
        if [ "$_restarted" = true ]; then
            warn "Could not verify background server restart. Try: ${_server_bin} start"
        else
            warn "Could not verify background server startup. Try: ${_server_bin} start"
        fi
        SERVER_START_STATUS="failed"
    fi
}

main() {
    parse_args "$@"
    OS="$(detect_os)"
    ARCH="$(detect_arch)"
    REGION="$(detect_region)"

    if [ -n "$ENGINE_ONLY" ]; then
        # Engine-only run: csghub-lite itself is already installed and is being
        # replaced by the caller, so only align the inference engine.
        printf "\n${BOLD}Aligning inference engine${NC}\n\n"
        install_llama_server
        printf "\n"
        return
    fi

    TOTAL_STEPS=6
    SERVER_START_STATUS="failed"
    printf "\n${BOLD}Installing ${BINARY_NAME}${NC}\n\n"

    # Step 1: Detect environment
    step 1 "$TOTAL_STEPS" "Detecting environment..."
    info "OS: ${OS}, Arch: ${ARCH}, Region: ${REGION}"

    # Step 2: Check existing installation
    step 2 "$TOTAL_STEPS" "Checking for existing installation..."
    check_existing

    # Step 3: Resolve version
    step 3 "$TOTAL_STEPS" "Resolving version..."
    VERSION="${CSGHUB_LITE_VERSION:-}"
    if [ -z "$VERSION" ]; then
        VERSION="$(get_latest_version)" || true
        if [ -z "$VERSION" ]; then
            error "Could not determine latest version. Set CSGHUB_LITE_VERSION env var manually."
        fi
    else
        case "$VERSION" in
            v*) ;;
            *)  VERSION="v${VERSION}" ;;
        esac
    fi
    info "Version: ${VERSION}"

    # Step 4: Download
    step 4 "$TOTAL_STEPS" "Downloading ${BINARY_NAME} ${VERSION}..."
    EXT="tar.gz"
    [ "$OS" = "windows" ] && EXT="zip"
    ARCHIVE_NAME="${BINARY_NAME}_${VERSION#v}_${OS}-${ARCH}.${EXT}"

    _github_url="https://github.com/${REPO}/releases/download/${VERSION}/${ARCHIVE_NAME}"
    _mirror_url="${SCION_DL_BASE}/download/${VERSION}/${ARCHIVE_NAME}"

    TMPDIR="$(mktemp -d)"
    ARCHIVE_PATH="${TMPDIR}/${ARCHIVE_NAME}"
    if ! region_download "$ARCHIVE_PATH" "$_github_url" "$_mirror_url"; then
        rm -rf "$TMPDIR"
        error "Failed to download ${BINARY_NAME} ${VERSION}."
    fi
    info "Download complete."

    # Step 5: Extract and install
    step 5 "$TOTAL_STEPS" "Installing..."
    case "$EXT" in
        tar.gz) tar xzf "$ARCHIVE_PATH" -C "$TMPDIR" ;;
        zip)    unzip -q "$ARCHIVE_PATH" -d "$TMPDIR" ;;
    esac

    BINARY_PATH="$(find "$TMPDIR" -name "$BINARY_NAME" -type f | head -1)"
    if [ -z "$BINARY_PATH" ]; then
        error "Binary not found in archive"
    fi
    chmod +x "$BINARY_PATH"

    EXISTING_BIN="$(command -v "$BINARY_NAME" 2>/dev/null || true)"
    resolve_install_dir "$EXISTING_BIN"
    ensure_dir_exists "$INSTALL_DIR"

    TARGET="${INSTALL_DIR}/${BINARY_NAME}"
    if [ "$OS" = "darwin" ] && [ -n "$EXISTING_BIN" ] && [ "$EXISTING_BIN" != "$TARGET" ]; then
        info "Installing to ${TARGET} instead of ${EXISTING_BIN} to avoid sudo on macOS."
    fi
    if [ -w "$INSTALL_DIR" ]; then
        mv "$BINARY_PATH" "$TARGET"
    else
        info "Requires root privileges to install to ${INSTALL_DIR}"
        run_privileged mv "$BINARY_PATH" "$TARGET"
    fi
    rm -rf "$TMPDIR"
    cleanup_previous_binary "$EXISTING_BIN" "$TARGET"

    ACTIVE_BIN="$(command -v "$BINARY_NAME" 2>/dev/null || true)"
    if [ -n "$ACTIVE_BIN" ] && [ "$ACTIVE_BIN" != "$TARGET" ]; then
        warn "Current PATH resolves ${BINARY_NAME} to ${ACTIVE_BIN}, not ${TARGET}"
    fi

    # Step 6: Install native inference engine(s) unless --no-engine is requested
    step 6 "$TOTAL_STEPS" "Setting up inference engine..."
    if [ -n "$NO_ENGINE" ]; then
        info "Skipping native inference engine installation (--no-engine)."
    else
        install_llama_server

        if [ "$OS" = linux ] && [ "${CSGHUB_LITE_INSTALL_MAYA:-1}" = 1 ] && command -v nvidia-smi >/dev/null 2>&1; then
            if [ "$ARCH" = amd64 ]; then
                if _maya_result=$("$TARGET" runtime install-maya 2>&1); then
                    info "$_maya_result"
                else
                    warn "$_maya_result"
                    case "$_maya_result" in
                        *"Maya CUDA libraries unavailable"*'not found'*)
                            if [ "${CSGHUB_LITE_AUTO_INSTALL_CUDA_LIBS:-1}" = 1 ] && try_install_cuda_libraries 12-9; then
                                "$TARGET" runtime install-maya || warn "Retry with: $TARGET runtime install-maya"
                            fi ;;
                    esac
                fi
            else
                info "No Maya runtime package for Linux/$ARCH yet."
            fi
        fi
    fi

    # Start API server in background by default after install
    start_csghub_lite_server "$TARGET"

    # Done
    printf "\n${GREEN}${BOLD}✔ ${BINARY_NAME} ${VERSION} installed successfully!${NC}\n\n"

    QUICKSTART_BIN="${BINARY_NAME}"
    if [ -n "$INSTALL_PATH_DIR" ]; then
        QUICKSTART_BIN="${TARGET}"
        warn "${INSTALL_DIR} is not on your current PATH yet."
        info "Added ${INSTALL_DIR} to future shells via ${INSTALL_PATH_PROFILE}"
        info "To use ${BINARY_NAME} in this shell now, run: export PATH=\"${INSTALL_PATH_DIR}:\$PATH\""
        info "Then run: hash -r"
        printf "\n"
    elif [ "$OS" = "darwin" ] && [ -n "$EXISTING_BIN" ] && [ "$EXISTING_BIN" != "$TARGET" ]; then
        QUICKSTART_BIN="${TARGET}"
        info "If your current shell still resolves the previous copy, run: hash -r"
        printf "\n"
    fi

    printf "${BOLD}Quick start:${NC}\n"
    if [ "$SERVER_START_STATUS" = "started" ] || [ "$SERVER_START_STATUS" = "restarted" ] || [ "$SERVER_START_STATUS" = "running" ]; then
        printf "  %s run Qwen/Qwen3-0.6B-GGUF    # Run a model\n" "$QUICKSTART_BIN"
        printf "  %s ps                          # List running models\n" "$QUICKSTART_BIN"
        printf "  %s stop                        # Stop background server\n" "$QUICKSTART_BIN"
    else
        printf "  %s start                       # Start background server\n" "$QUICKSTART_BIN"
        printf "  %s run Qwen/Qwen3-0.6B-GGUF    # Run a model\n" "$QUICKSTART_BIN"
        printf "  %s ps                          # List running models\n" "$QUICKSTART_BIN"
    fi
    printf "  %s login                       # Set CSGHub token\n" "$QUICKSTART_BIN"
    printf "  %s --help                      # Show all commands\n" "$QUICKSTART_BIN"
    printf "\n"
    printf "${BOLD}Web UI:${NC}\n"
    if [ "$SERVER_START_STATUS" = "stale" ]; then
        printf "  Existing server could not be restarted automatically. Run ${CYAN}%s stop && %s start${NC}.\n" "$QUICKSTART_BIN" "$QUICKSTART_BIN"
    elif [ "$SERVER_START_STATUS" = "started" ] || [ "$SERVER_START_STATUS" = "restarted" ] || [ "$SERVER_START_STATUS" = "running" ]; then
        printf "  Server is already running. Open ${CYAN}http://localhost:11435${NC} in your browser.\n"
    else
        printf "  Start the server and open ${CYAN}http://localhost:11435${NC} in your browser.\n"
    fi
    printf "  Dashboard, Marketplace, Library and Chat are all available.\n"
    printf "\n"

    printf "${BOLD}Want more?${NC}\n"
    printf "  Visit ${CYAN}https://opencsg.com${NC} for advanced features,\n"
    printf "  enterprise solutions, and the full CSGHub platform.\n"
    printf "\n"
}

main "$@"
