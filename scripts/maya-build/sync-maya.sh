#!/usr/bin/env bash
# Build and publish the pinned upstream release. Use --build-only for local CI.
set -euo pipefail
export PYTHONDONTWRITEBYTECODE=1
recipe=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$recipe/../.." && pwd)
tag=latest
target=all
publish=1
publish_only=0
while (($#)); do
    case "$1" in
        --tag) tag=${2:?missing tag}; shift 2 ;;
        --target) target=${2:?missing target}; shift 2 ;;
        --build-only) publish=0; shift ;;
        --publish-only) publish_only=1; shift ;;
        *) echo "Usage: $0 [--tag vX.Y.Z|latest] [--target ampere|sm120|all] [--build-only|--publish-only]" >&2; exit 2 ;;
    esac
done
if [[ -f ~/.myshrc ]]; then source ~/.myshrc >/dev/null; fi
if [[ $tag == latest ]]; then
    tag=$(curl -fsSL --retry 3 https://api.github.com/repos/mw00/project-maya/releases/latest | python3 -c 'import json,sys;print(json.load(sys.stdin)["tag_name"])')
fi
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "Invalid Maya release tag" >&2; exit 2; }
base=${MAYA_BUILD_DIR:-$HOME/.csghub-lite/maya-build}
case "$target" in
    all)
        set -- --tag "$tag"
        if ((!publish)); then set -- "$@" --build-only; fi
        if ((publish_only)); then set -- "$@" --publish-only; fi
        for variant in ampere sm120; do
            "$recipe/sync-maya.sh" "$@" --target "$variant"
        done
        exit ;;
    ampere) work=$base/$tag ;;
    sm120) work=$base/sm120/$tag ;;
    *) echo "Unknown Maya target: $target" >&2; exit 2 ;;
esac
mkdir -p "$work"/{wheels,tmp}
cd "$work"
export TMPDIR="$work/tmp" TMP="$work/tmp" TEMP="$work/tmp" PIP_CACHE_DIR="$work/pip-cache"
publish_release() {
    secrets="$(git -C "$root" rev-parse --path-format=absolute --git-common-dir)/../local/secrets.env"
    if [[ -f $secrets ]]; then set -a; source "$secrets"; set +a; fi
    unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy
    "${PYTHON_BIN:-python3}" "$recipe/publish.py" "$work/out" "$tag" "$target"
}
if ((publish_only)); then
    ((publish)) || { echo "Choose only one publish mode" >&2; exit 2; }
    publish_release
    exit
fi
if [[ ! -d maya/.git ]]; then git clone --depth 1 --branch "$tag" https://github.com/mw00/project-maya.git maya; fi
commit=$(git -C maya rev-parse HEAD)
[[ $(git -C maya rev-parse "$tag^{commit}") == "$commit" && v$(cat maya/VERSION) == "$tag" ]]
pin=$(sed -n 's/^LLAMA_CPP_COMMIT = "\([a-f0-9]*\)"$/\1/p' maya/setup.py)
[[ $pin =~ ^[a-f0-9]{40}$ ]]
if [[ ! -d llama/.git ]]; then
    git init -q llama
    git -C llama fetch --depth=1 https://github.com/ggml-org/llama.cpp.git "$pin"
    git -C llama checkout --detach FETCH_HEAD
fi
[[ $(git -C llama rev-parse HEAD) == "$pin" ]]
# Reuse the verified release bytes on this publisher, including after an
# interrupted upload. Build-only intentionally rebuilds from the pinned trees.
if ((publish)) && [[ -f out/manifest.json ]] && python3 - "$tag" "$commit" "$pin" "$target" <<'PYMETA'
import json, pathlib, sys
manifest = json.loads(pathlib.Path("out/manifest.json").read_text())
expected_sm = {"ampere": ["8.0", "8.6"], "sm120": ["12.0"]}[sys.argv[4]]
sys.exit((manifest["tag"], manifest["commit"], manifest["llama_commit"]) != tuple(sys.argv[1:4]) or manifest["sm"] != expected_sm)
PYMETA
then
    publish_release
    exit
fi
# CMake uses git apply for the fused MMQ kernel patch. Supply the pinned
# Ubuntu binary so the cross-build container can run entirely offline.
git_deb=git_2.34.1-1ubuntu1.18_amd64.deb
if [[ ! -f $git_deb ]]; then
    curl -fsSL --retry 2 "https://mirrors.aliyun.com/ubuntu/pool/main/g/git/$git_deb" -o git.tmp ||
        curl -fsSL --retry 2 "https://launchpad.net/ubuntu/+archive/primary/+files/$git_deb" -o git.tmp
    mv git.tmp "$git_deb"
fi
echo "9551f894b8acd4a748ecec4a63678e359b9f05d2bbe7227584e2b9e8bb42ef88  $git_deb" | shasum -a 256 -c -
python_url=https://github.com/astral-sh/python-build-standalone/releases/download/20261124/cpython-3.11.18%2B20261124-x86_64-unknown-linux-gnu-install_only_stripped.tar.gz
if [[ ! -f python.tgz ]]; then curl -fLSs --retry 3 "$python_url" -o python.tmp && mv python.tmp python.tgz; fi
echo 'd873f435e58d396a18858d4f52a335f1abe8cea385cb9d411ec511f958249d54  python.tgz' | shasum -a 256 -c -
python3 - <<'PY'
import ast, pathlib
nodes = ast.parse(pathlib.Path("maya/setup.py").read_text()).body
deps = next(ast.literal_eval(n.value) for n in nodes if isinstance(n, ast.Assign)
            and any(isinstance(t, ast.Name) and t.id == "PY_PACKAGES" for t in n.targets))
pathlib.Path("requirements.txt").write_text("\n".join(d for d in deps if d not in ("cmake", "ninja")) + "\n")
PY
wheel_args=( --disable-pip-version-check --dest wheels --only-binary=:all: --implementation cp --abi cp311 --python-version 311 \
    --platform manylinux_2_28_x86_64 --platform manylinux2014_x86_64 --platform manylinux_2_17_x86_64 \
    -r requirements.txt 'typing-extensions>=4.4.0' 'cmake==3.31.6' 'ninja==1.11.1.4')
if ! python3 -m pip download "${wheel_args[@]}" --no-index --find-links=wheels > "$work/tmp/wheel-check.log" 2>&1; then
    python3 -m pip download "${wheel_args[@]}" --find-links=wheels
fi
image=${MAYA_CUDA_IMAGE:-nvidia/cuda:12.9.1-devel-ubuntu22.04}
docker run --rm --platform linux/amd64 -v "$work:/work" -v "$recipe:/recipe:ro" \
    -e MAYA_TARGET="$target" -e MAYA_BUILD_JOBS="${MAYA_BUILD_JOBS:-2}" "$image" bash /recipe/build-linux.sh
python3 "$recipe/package.py" "$work" "$tag" "$commit" "$pin" "$target"
if ((publish)); then publish_release; fi
