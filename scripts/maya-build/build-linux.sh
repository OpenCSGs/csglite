#!/usr/bin/env bash
# Runs inside the Ubuntu 22.04 CUDA devel image, with inputs at /work.
set -euo pipefail
cd /work
export TMPDIR=/work/tmp TMP=/work/tmp TEMP=/work/tmp
mkdir -p "$TMPDIR" stage /work/stubs
ln -sf /usr/local/cuda/lib64/stubs/libcuda.so /work/stubs/libcuda.so.1
export LD_LIBRARY_PATH="/work/stubs:/usr/local/cuda/lib64:${LD_LIBRARY_PATH:-}"
export LDFLAGS="-Wl,-rpath-link,/work/stubs"
export PYTHONDONTWRITEBYTECODE=1
mkdir -p /work/build-git/usr/bin
dpkg-deb --fsys-tarfile git_2.34.1-1ubuntu1.18_amd64.deb | tar -xO ./usr/bin/git > /work/build-git/usr/bin/git.tmp
chmod 755 /work/build-git/usr/bin/git.tmp
mv /work/build-git/usr/bin/git.tmp /work/build-git/usr/bin/git
export PATH="/work/build-git/usr/bin:$PATH"
tar xzf python.tgz -C stage
python=/work/stage/python/bin/python3
"$python" -m pip install --no-index --no-compile --find-links=wheels --target=/work/build-tools cmake ninja
export PATH="/work/stage/python/bin:/work/build-tools/bin:$PATH" PYTHONPATH=/work/build-tools
# Wheels install a small Python entrypoint; use the real executables.
export PATH="/work/build-tools/cmake/data/bin:/work/build-tools/ninja/data/bin:$PATH"
case "${MAYA_TARGET:-ampere}" in
    ampere) architectures='80;86'; expected_sm='80 86' ;;
    sm120) architectures='120'; expected_sm='120' ;;
    *) echo "Unknown Maya target" >&2; exit 2 ;;
esac
cmake -S maya -B build -G Ninja -DCMAKE_MAKE_PROGRAM=/work/build-tools/bin/ninja \
    -DCMAKE_BUILD_TYPE=Release -DMAYA_ENABLE_CUDA=ON -DMAYA_NATIVE_EXPERTS=ON \
    -DMAYA_BUILD_TESTS=OFF -DMAYA_PORTABLE=ON "-DCMAKE_CUDA_ARCHITECTURES=$architectures" \
    -DMAYA_GGML_DIR=/work/llama
cmake --build build --target maya --parallel "${MAYA_BUILD_JOBS:-2}"
mkdir -p stage/{bin,data,third_party/llama.cpp,licenses}
install -m755 build/maya stage/bin/maya
strip --strip-debug stage/bin/maya
cp -a maya/{serve,tools} stage/
cp maya/{VERSION,LICENSE*,maya.py,setup.py} stage/
cp maya/data/expert-profile-glm.bin stage/data/
cp -a llama/gguf-py stage/third_party/llama.cpp/
cp llama/LICENSE stage/licenses/llama.cpp.txt
unset PYTHONPATH
"$python" -m pip install --no-index --no-compile --find-links=wheels -r requirements.txt
"$python" -m pip freeze > stage/python-packages.txt
sha256sum wheels/*.whl > stage/wheels.sha256
{ nvcc --version; cmake --version; gcc --version; } > stage/toolchain.txt
cp /recipe/launch.py stage/
"$python" stage/serve/server.py --help >/dev/null
"$python" stage/tools/iq_pack.py --help >/dev/null
# No GPU on cross-builders. Check dynamic dependencies against the CUDA stubs.
ldd stage/bin/maya > /work/dependencies.txt
if grep -q 'not found' /work/dependencies.txt; then
    echo "unresolved Maya runtime libraries" >&2; exit 1
fi
stage/bin/maya --help > /work/native-help.txt 2>&1
cuobjdump --list-elf stage/bin/maya > /work/cuda-targets.txt
for sm in $expected_sm; do grep -q "sm_$sm" /work/cuda-targets.txt; done
"$python" /recipe/smoke.py /work/stage maya/data/glm5-synth.gguf
(cd stage && "$python" -m unittest serve.test_responses_tools \
    serve.test_stop.ServerStops.test_parent_pipe_closed serve.test_stop.ServerStops.test_sigterm)
