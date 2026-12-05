# 网关模型服务

先运行 `csghub-lite start`。发布服务时选择对调用方公开的模型名，使用 `--member 来源=模型ID` 绑定实际提供推理的模型。默认策略为加权分流（`weighted`），新会话按权重分配，已有会话优先沿用上次成功的来源。可用 `--policy failover` 按成员指定顺序故障切换，或用 `--policy fixed` 固定为单个来源。

```sh
csghub-lite gateway publish lab-chat --member local=org/chat --member cloud=org/chat
csghub-lite gateway services
csghub-lite gateway usage --period month --service lab-chat
```

客户端向网关请求模型 `lab-chat`。停用和恢复服务时，使用创建响应或服务清单中的管理字段 `id`。停用会保留成员配置。

```sh
csghub-lite gateway unpublish SERVICE_MANAGEMENT_ID
csghub-lite gateway enable SERVICE_MANAGEMENT_ID
```

用量查询默认最近一周，`--period` 可选 `week`、`month`、`year`。`--provider` 按提供方过滤，`--service` 可以传入服务管理 ID、名称或公开模型名。结果以 JSON 输出。

## 把局域网模型共享到 CSGHub

启动本机服务后，可以用一条命令接入局域网的 OpenAI 兼容 endpoint、按上游模型的能力发布服务并向 SaaS 提交审核。将 `--endpoint` 换成 Lite 所在机器能访问的 API 基址，`--model` 填上游模型 ID。以下示例适用于 macOS 和 Linux shell，`CSGHUB_TOKEN` 为用户的 CSGHub Access Token。

```sh
csghub-lite gateway share lab-chat \
  --endpoint http://192.168.1.20:8000/v1 --model org/chat \
  --token "$CSGHUB_TOKEN" --name office-chat --description "办公室推理节点" \
  --prompt-price 100 --completion-price 200 --max-concurrency 4
```

- **账号和地址**　已登录可省略 `--token`。默认 SaaS 沿用当前配置。私有化部署可在同一条命令追加 `--server-url https://hub.example.com --ai-gateway-url https://gateway.example.com/aigateway`。前者是验证用户 token 的 CSGHub 平台，本机会连接后者并向其提交申请。显式传入的地址和 token 会保存为本机服务配置，供 CLI 退出后继续提供推理。切换 CSGHub 平台时需提供该平台的 token。和重新登录一样，设置 token 会清除之前手动配置的云端 API key。
- **上游认证**　模型 endpoint 需要认证时加 `--api-key`，自定义请求头使用可重复的 `--header NAME=VALUE`。`--endpoint-name` 指定本地提供方名称，默认与服务名相同。
- **共享参数**　`--name` 指定 SaaS 上的模型名，默认使用服务名。输入和输出价格均须填写，单位为人民币分／百万 token，免费填 `0`。图片服务可用 `--media-price` 按张计价，单位为分。`--max-concurrency` 默认为 `4`。
- **审核与重试**　命令会开启本机端侧连接。通过 `csghub-lite edge applications` 查看审核状态，审核通过后可在线调用。申请失败时，已建立的本地 endpoint 和服务可继续使用。如果提交时连接中断，先查看申请列表，再决定是否重新提交。

已有网关模型服务可以直接共享，包括图像、向量、音频和决策服务。`lab-chat` 对应 `gateway services` 输出里的 `model` 字段。

```sh
csghub-lite gateway share lab-chat --prompt-price 0 --completion-price 0
```

也可以先单独添加 endpoint。命令会输出 `id` 和可直接用于 `gateway publish --member` 的 `source`。下例中的 `provider:PROVIDER_ID` 替换为返回的 `source`。

```sh
csghub-lite gateway add-endpoint office --endpoint http://192.168.1.20:8000/v1
csghub-lite gateway publish lab-chat --member provider:PROVIDER_ID=org/chat
```
