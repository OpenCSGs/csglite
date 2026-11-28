# 同步 Project Maya

从 [上游 release](https://github.com/mw00/project-maya/releases) 获取源码，在 Ubuntu 22.04 的 Linux amd64 容器中编译 GLM 引擎，连同独立 CPython、HTTP 服务、离线依赖、pack 工具和模板发布到现有阿里云 OSS。

```bash
# 默认取上游 latest，也可显式指定 --tag v1.1.84
scripts/maya-build/sync-maya.sh
# 仅构建 Colab G4 / Blackwell sm120 包
scripts/maya-build/sync-maya.sh --tag v1.1.84 --target sm120 --build-only
# 仅构建、打包和烟测
scripts/maya-build/sync-maya.sh --tag v1.1.84 --build-only
# 使用同一份已经构建好的字节重试上传
scripts/maya-build/sync-maya.sh --tag v1.1.84 --publish-only
```

发布机需要 Bash、Git、Docker、curl、shasum、Python 3 和 pip。OSS 发布使用与 AI 应用同步相同的 oss2 库，可通过 PYTHON_BIN 指定安装了 oss2 的 Python。脚本从主工作区的 local/secrets.env 自动读取既有 STARHUB_OSS 配置，发布环境也可以注入同名变量。工作目录默认为 ~/.csghub-lite/maya-build/，可通过 MAYA_BUILD_DIR 覆盖。MAYA_BUILD_JOBS 控制容器内并发，默认 2。

每个目标和 tag 的 out/ 包含压缩包和 manifest.json，后者记录平台、CUDA、SM、驱动要求、Maya 与 llama.cpp 的源码版本、分片摘要以及包的字节数和 SHA256。先回读并校验 maya-releases/<tag>/ 下的压缩包，再发布并校验 manifest，最后推进 maya-releases/latest。已经发布的同名文件只接受相同摘要。安装器通过公开 HTTPS 下载，无需 OSS 凭据。

默认同步同一上游版本的两个原生 CUDA 包：Ampere（sm80/sm86）沿用原发布目录，Colab G4（sm120）使用 maya-releases/sm120/ 下独立的 manifest、压缩包及 latest 指针。两个目标均为 Linux amd64、AVX2 和 Maya-S v2 IQ2_XXS 三片 GGUF。可通过 --target ampere 或 --target sm120 单独重试。CUDA 用户态库采用宿主系统版本。模型权重独立下载。更新上游时需复核模型目录、分片尺寸、摘要、引擎参数和兼容范围。

GPU 实机验收使用标准安装脚本，在 runtime status maya 中确认版本和可用性，运行同一组 GGUF，检查 model-config 的 effective_backend、生成、流式工具调用和 stop 后显存回收。A/B 通过已有的 per-model backend 分别固定 maya 和 llama，记录首次 pack 时间、冷/热启动、8K/32K 首 token 延迟、并发 1/4 的生成速度及 RAM/VRAM 峰值。
