# Google Gemini API 兼容调研：GitHub Copilot `gemini-4-neon` 实测与 Magpie / OpenCode / Pi 实现对比

整理与实测日期：2026-12-01。

目标：定位 GitHub Copilot 新增模型 `gemini-4-neon` 在 Copilot Chat 中无法选作 `ANTHROPIC_DEFAULT_OPUS_MODEL` 的原因，梳理 Magpie、OpenCode 与 Pi（含 PR `earendil-works/pi#12614`）兼容 Google Gemini 各协议形态的做法，为后续 Gateway 适配提供依据。

## 结论

- GitHub Copilot 上游仅对 `gemini-4-neon` 开放 `/chat/completions`；直接调用上游 `/responses` 返回 `400 unsupported_api_for_model`，调用 `/v1/messages` 返回 `400 no_available_model_endpoints`，调用 `/interactions` 返回 `400 This model does not support /interactions.`（`unsupported_api_for_model`），调用各 `generateContent` 路径返回 `404`（`/models/*` 为 `405`）。
- 实测抓包本地 GitHub Copilot CLI（`1.0.118-3`，`copilot --model gemini-4-neon -p "Hello?"` 及多轮工具调用）确认：官方 CLI 同样通过 `POST /chat/completions`（OpenAI Chat Completions SSE，请求体 `zstd` 压缩）与 `gemini-4-neon` 通信，并在请求中使用 `temperature: 1`、`reasoning_effort: "medium"`、`tool_choice: "validated"`，在工具调用续轮的 `assistant` 消息顶层回传 `reasoning_opaque`。
- Copilot Chat 的 Provider 模型列表与 LLM Gateway 的模型开关列表按目录全量展示，因此可见 `gemini-4-neon`；`ANTHROPIC_DEFAULT_OPUS_MODEL` 选择框与 `/v1/models` 通过 `agentconfig.Compatible` 和 `supportsMessages` 过滤，仅放行 `/v1/messages` 和 `/responses` 模型。当前 `localproxy` 只实现了 `/v1/messages` 与 `/responses` 互转，缺少 `/v1/messages` 到 `/chat/completions` 的协议适配。
- GitHub Copilot 上的 `gemini-4-neon` 在 `/chat/completions` 中通过 `reasoning_text` 和 `reasoning_opaque` 返回思维链摘要与加密推理态。多轮工具调用实测显示：回传 `reasoning_opaque` 时第二轮 `prompt_tokens` 为 `210`（还原了首轮 `55` 个 `reasoning_tokens`）；省略该字段或填入 `skip_thought_signature_validator` 均返回 HTTP 200，但 `prompt_tokens` 降为 `155`，首轮推理态静默丢失。
- 三个参考项目覆盖了三种 Google Gemini 协议形态：原生 `generateContent`（AI Studio / Vertex AI）、Google Interactions API（Pi PR `#12614`）以及 OpenAI Chat Completions 兼容层（AI Studio `extra_content.google.thought_signature` 与 Copilot `reasoning_opaque`）。

## 一、GitHub Copilot `gemini-4-neon` 实测与过滤链路

### 1.1 Copilot Chat 内部过滤链路

| 界面 / 接口 | 代码位置 | 过滤规则 | `gemini-4-neon` 结果 |
| --- | --- | --- | --- |
| Provider 模型列表 | `internal/provider/github/models.go` | `model_picker_enabled != false` | 显示 |
| LLM Gateway Models 开关 | `internal/desktop/forwarding_models.go` | 全量 `profile.Models` | 显示 |
| Gateway `GET /{profile}/models` | `internal/localproxy/server.go` | 已启用模型全量返回 | 返回 `github-copilot/gemini-4-neon` |
| `ANTHROPIC_DEFAULT_*` 选择框 | `internal/desktop/forwarding_models.go:78`<br>`internal/agentconfig/config.go:37` | `agentconfig.Compatible`：仅允许 `/v1/messages` 或 `/responses` | 被过滤 |
| Gateway `GET /{profile}/v1/models` | `internal/localproxy/anthropic_models.go`<br>`internal/localproxy/models.go:69` | `supportsMessages`：仅允许 `/v1/messages` 或 `/responses` | 被过滤 |
| Gateway `POST /{profile}/v1/messages` / `/responses` | `internal/localproxy/server.go:341` | 仅在 `/v1/messages` 与 `/responses` 间转换 | HTTP 400 |

### 1.2 上游 `/models` 元数据与端点探测

2026-12-01 对 `https://api.enterprise.githubcopilot.com/models` 实测返回的关键字段：

```json
{
  "id": "gemini-4-neon",
  "name": "Gemini 4 Neon",
  "vendor": "Google",
  "supported_endpoints": ["/chat/completions"],
  "capabilities": {
    "limits": {
      "max_context_window_tokens": 1048576,
      "max_output_tokens": 65536,
      "max_prompt_tokens": 983040,
      "vision": {
        "supported_media_types": [
          "image/jpeg", "image/png", "image/webp",
          "image/heic", "image/heif", "application/pdf"
        ]
      }
    },
    "supports": {
      "parallel_tool_calls": true,
      "reasoning_effort": ["low", "medium", "high", "xhigh"],
      "streaming": true,
      "tool_calls": true,
      "vision": true
    }
  }
}
```

直接请求上游各端点与参数的结果：

| 请求 | HTTP | 响应要点 |
| --- | --- | --- |
| `POST /responses` | 400 | `{"code":"unsupported_api_for_model","message":"model gemini-4-neon does not support Responses API."}` |
| `POST /v1/messages` | 400 | `{"code":"no_available_model_endpoints","message":"no model endpoints available given user constraints"}` |
| `POST /interactions` | 400 | `{"error":{"code":400,"message":"This model does not support /interactions.","details":[{"reason":"unsupported_api_for_model"}]}}`（服务端已注册 `/interactions` 路由，当前账号下 `gemini-4-neon` 未开启） |
| `POST /v1beta/interactions` / `/v1beta/interactions:createPerUserQuota` / `/v1/interactions` | 404 | `404 page not found` |
| `POST /v1beta/models/gemini-4-neon:generateContent` / `:streamGenerateContent?alt=sse` / `/v1/models/...` / `/generateContent` | 404 | `404 page not found`（`POST /models/gemini-4-neon:generateContent` 与 `POST /models/gemini-4-neon` 均落入 `GET /models/{id}` 路由返回 `405`） |
| `POST /chat/completions` (`reasoning_effort: "xhigh"`) | 200 | 正常返回 `content`、`reasoning_text`、`reasoning_opaque`、`usage.reasoning_tokens` |
| `POST /chat/completions` (`reasoning_effort: "max"`) | 400 | `invalid_reasoning_effort`：`supported values: [low medium high xhigh]` |
| `POST /chat/completions` (`reasoning_effort: "none"`) | 400 | `invalid_reasoning_effort`：`supported values: [low medium high xhigh]` |

流式 `/chat/completions` 调用工具时，`reasoning_opaque` 与 `tool_calls` 出现在同一个 chunk 的 `delta` 中：

```json
{
  "choices": [{
    "index": 0,
    "delta": {
      "role": "assistant",
      "content": null,
      "tool_calls": [{
        "index": 0,
        "id": "call_MHxIUk8zeVVUQW1JSWtPNHBlbXE",
        "type": "function",
        "function": {"name": "get_weather", "arguments": "{\"city\":\"Paris\"}"}
      }],
      "reasoning_opaque": "SNoNYlve6JYy17xPIP8zpvRI..."
    }
  }]
}
```

### 1.3 多轮工具调用 `reasoning_opaque` 回放对照

首轮请求触发 `get_weather(city="Tokyo")`，返回 `reasoning_tokens: 55` 和长度为 `1136` 字符的 `reasoning_opaque`。第二轮附上 `role: "tool"` 结果，仅改变上一条 `assistant` 消息中的 `reasoning_opaque`：

| 第二轮 `assistant` 消息写法 | HTTP | `prompt_tokens` | `reasoning_tokens` | 行为 |
| --- | --- | --- | --- | --- |
| 原样携带首轮 `reasoning_opaque` + `reasoning_text` | 200 | `210` | `26` | 还原首轮 55 推理 token，继续推理后回复 |
| 省略 `reasoning_opaque` | 200 | `155` | 无 | 丢弃首轮 55 推理 token，直接作答 |
| `reasoning_opaque: "skip_thought_signature_validator"` | 200 | `155` | 无 | Copilot 忽略无法解封的 opaque，效果等同省略 |

此外，在 `max_tokens: 64` 的短测试中，`reasoning_tokens` 占满全部 64 token，导致 `content: ""`、`finish_reason: "length"`。

### 1.4 GitHub Copilot CLI 抓包实测（`copilot --model gemini-4-neon`）

使用本机 `GitHub Copilot CLI 1.0.118-3`，通过本地 HTTPS MITM 代理（`HTTPS_PROXY` + `COPILOT_SYSTEM_PROXY=0` + `NODE_EXTRA_CA_CERTS`）抓取了单轮 `copilot --model gemini-4-neon -p "Hello?"` 以及续轮工具调用（`--resume ... --allow-tool view -p "Read the first line of go.mod..."`）的完整 HTTP 流量。

尽管 `copilot help environment` 中已记录 BYOK 实验选项 `COPILOT_PROVIDER_TYPE=google`（用于直连 Google 原生 Interactions API），CLI 访问 GitHub Copilot 上游的 `gemini-4-neon` 仍完全使用 **OpenAI Chat Completions SSE**（`POST https://api.enterprise.githubcopilot.com/chat/completions`）。

#### 请求头与传输细节

| Header | 实测值 | 说明 |
| --- | --- | --- |
| `Content-Encoding` | `zstd` | 请求体使用 zstd 压缩（本例 38 个工具 + 系统提示压缩后约 31.8 KB） |
| `Accept-Encoding` | `zstd,gzip,deflate,br` | 接受压缩响应 |
| `X-Github-Api-Version` | `2026-08-01` | 与 `/models` 请求一致 |
| `Copilot-Integration-Id` | `copilot-developer-cli` | 搭配 `Copilot-Harness-Id: copilot-sdk`、`Editor-Version: copilot-cli/1.0.118-3` |
| `X-Stainless-Helper-Method` | `stream` | OpenAI Node SDK（Stainless）流式标记 |
| `X-Initiator` | `user` / `agent` | 用户触发首轮为 `user`，工具结果续轮切换为 `agent` |

#### 请求体关键字段（`copilot --model gemini-4-neon -p "Hello?"`）

```json
{
  "model": "gemini-4-neon",
  "messages": [
    { "role": "system", "content": "You are the GitHub Copilot CLI, ..." },
    { "role": "user", "content": "<system_reminder>...</system_reminder>" },
    { "role": "user", "content": "<current_datetime>...</current_datetime>\n\nHello?" }
  ],
  "reasoning_effort": "medium",
  "temperature": 1,
  "snippy": { "enabled": false },
  "tool_choice": "validated",
  "tools": [
    {
      "type": "function",
      "function": {
        "name": "powershell",
        "description": "...",
        "parameters": { "type": "object", "properties": { "..." }, "required": ["command", "description"] }
      }
    }
  ],
  "stream": true,
  "stream_options": { "include_usage": true }
}
```

抓包中几个值得注意的适配细节：

- **`tool_choice: "validated"`**：对应 Gemini `functionCallingConfig.mode = "VALIDATED"`，约束模型调用已声明工具或输出自然语言。
- **`temperature: 1`**：遵循 Google 对 Gemini 3/4 思考模型的默认温度建议。
- **Tool Schema 预处理**：38 个工具均为标准 OpenAI `function` 定义，均未设置 `strict` 或 `cache_control` / `copilot_cache_control`；CLI 在发送前已将 `minLength`、`maxLength`、`minItems`、`maxItems` 等约束关键字从 schema 字段移除并折叠进 `description` 文本（如 `{minLength: 1, maxLength: 400}`），同时保留 `anyOf`、`oneOf`、`additionalProperties`、`enum`、`default`。
- **隐式前缀缓存**：请求中未出现任何显式缓存标记，但上游仍自动命中约 90% 的前缀缓存（三轮 `cached_tokens / prompt_tokens` 分别为 `18063 / 20123`、`18066 / 20203`、`18154 / 20358`）。

#### SSE 响应与多轮 `reasoning_opaque` 回放行为

1. **单轮纯文本（`"Hello?"`）**：
   - 前两个 chunk 输出 `delta.content`，`usage` 全为 `0`；
   - 末尾 chunk 同时携带 `finish_reason: "stop"`、`delta.reasoning_opaque`（base64 密文）、`usage`（`prompt_tokens: 20123`、`cached_tokens: 18063`、`completion_tokens: 40`、`reasoning_tokens: 25`）和 `copilot_usage`；
   - 三次抓包中均未返回 `reasoning_text`，仅返回 `reasoning_opaque` 与 `usage.reasoning_tokens`。
2. **工具调用轮与回放差异**：
   - 第 2 轮触发 `view(go.mod)` 时，chunk 1 输出正文 `"Checking the first line of go.mod."`，chunk 2 在同一 `delta` 中同时返回 `tool_calls`（`id: "call_MHxSbERjTVh6eVlGcGRJSklTR0U"`）和 1408 字符的 `reasoning_opaque`，chunk 3 返回 `finish_reason: "tool_calls"` 与最终 `usage`（`reasoning_tokens: 87`）。
   - 第 3 轮（`X-Initiator: agent`）回传历史时：
     - 第 1 轮的**纯文本** `assistant` 消息（`idx: 3`）仅发送 `{"role": "assistant", "content": "..."}`，未附带第 1 轮的 `reasoning_opaque`；
     - 第 2 轮含 **`tool_calls`** 的 `assistant` 消息（`idx: 5`）将 `reasoning_opaque` 放在消息对象顶层一并回传，紧接标准 `role: "tool"` 消息：

```json
{
  "reasoning_opaque": "9u20JjzwkSnBX662IX/uvCrFkDGTAtUb9gu5bIXt...",
  "role": "assistant",
  "content": "Checking the first line of `go.mod`.",
  "tool_calls": [
    {
      "id": "call_MHxSbERjTVh6eVlGcGRJSklTR0U",
      "type": "function",
      "function": {
        "name": "view",
        "arguments": "{\"path\":\"C:\\\\repo\\\\copilotchat\\\\go.mod\",\"view_range\":[1,1]}"
      }
    }
  ]
}
```

---

## 二、Gemini 的三种 API 协议形态

| 维度 | 1. 原生 `generateContent`（AI Studio / Vertex） | 2. Google Interactions API（AI Ultra，Pi PR `#12614`） | 3. OpenAI Chat Completions 兼容层 |
| --- | --- | --- | --- |
| 端点 | `POST /v1beta/models/{model}:streamGenerateContent?alt=sse` | `POST /v1beta/interactions:createPerUserQuota` | AI Studio `/v1beta/openai/chat/completions`<br>Copilot `/chat/completions` |
| 系统提示 | `systemInstruction`（`Content` 对象） | `system_instruction`（字符串） | `messages[role="system"]` |
| 对话历史 | `contents[]`（`role: "user" \| "model"` + `parts[]`） | `input[]` 扁平步骤数组（`store: false` 无状态） | `messages[]` |
| 工具声明 | `tools[].functionDeclarations[]`（`parametersJsonSchema` 或 `parameters`） | `tools[]` 扁平项 `{type:"function", name, description, parameters}` | `tools[].function` |
| 思维配置 | `generationConfig.thinkingConfig`: `includeThoughts` + `thinkingLevel`（Gemini 3/4）或 `thinkingBudget`（Gemini 2.5） | `generation_config`: `thinking_level` + `thinking_summaries: "auto"` | Copilot: `reasoning_effort`（`low`/`medium`/`high`/`xhigh`） |
| 推理签名位置 | `Part.thoughtSignature`（可挂在 thought、text 或 `functionCall` part 上） | 独立步骤 `{type:"thought", signature, summary}` | AI Studio: `tool_calls[].extra_content.google.thought_signature`<br>Copilot: `message.reasoning_opaque` / `delta.reasoning_opaque` |
| 跨模型/缺签处理 | 缺签触发 400；可填 `skip_thought_signature_validator` | 无签名 `function_call` 前插 `{type:"thought", signature:"skip_thought_signature_validator"}` | AI Studio 同左；Copilot 静默忽略缺签并丢失推理 |
| 流式事件 | 增量 `candidates[0].content.parts[]` | `step.start` / `step.delta` / `step.stop` / `interaction.completed` | 标准 `choices[0].delta` |
| 用量字段 | `usageMetadata`: `promptTokenCount`, `candidatesTokenCount`, `thoughtsTokenCount`, `cachedContentTokenCount` | `interaction.usage`: `total_input_tokens`, `total_output_tokens`, `total_thought_tokens`, `total_cached_tokens` | `usage`: `prompt_tokens`, `completion_tokens`, `reasoning_tokens`, `prompt_tokens_details.cached_tokens` |

---

## 三、Magpie、OpenCode 与 Pi 实现对比

### 3.1 Magpie（`.referencce/magpie`）

Magpie 作为多协议本地网关，通过统一的内部表示 `Request` 实现 Native Gemini、Vertex AI、OpenAI Chat 与 Anthropic Messages 之间的双向转换（不含 Interactions API）。

#### 核心文件
- `internal/gateway/gemini.go`：原生 Gemini 解析（`parseGemini`）、构建（`buildGemini`）、流式编码（`geminiEncoder`）、snake_case→camelCase 归一化（`geminiCamel`）。
- `internal/gateway/gemini_schema.go`：工具 schema 清洗（`geminiSchemaShapes`、`geminiToolTypes`）。
- `internal/gateway/gemini_signature.go`：`thoughtSignature` 跨 Chat 客户端保活。
- `internal/gateway/copilot_opaque.go`：Copilot `reasoning_opaque` 侧信道持久化与回注。
- `internal/gateway/vertex.go`：Vertex AI 端点与 `thinkingConfig` 映射。

#### 关键设计
1. **Gemini `thoughtSignature` 跨协议保活（`gemini_signature.go`）**
   - 原生 Gemini 要求多轮工具调用时，在带思维链的 `functionCall` 上回传 `thoughtSignature`，否则返回 `400 Function call is missing a thought_signature`。
   - AI Studio 的 Chat 兼容端点通过 `tool_calls[].extra_content.google.thought_signature` 收发签名，但普通 Chat / Anthropic 客户端会丢弃未知扩展字段。
   - Magpie 把签名编码进下发给客户端的 `tool_call.id`，并在回传时剥离还原。由于签名可达数 KB，会触发客户端对 ID 长度或索引的限制，Magpie 将签名字节落盘，ID 只携带短引用：
     ```text
     下发给客户端: call_abc__tsk16__<16位存储key>
     客户端回传后: 还原 id = "call_abc"，并将签名写回 extra_content.google.thought_signature
     ```
   - 通过长度标记校验截断：若客户端截短了 ID，按无签名处理，避免把残缺 base64 发给 Gemini 触发 `400 Corrupted thought signature`。
   - 当某一步的 `functionCall` 均无签名时，才在该步写入 Google 文档规定的占位值 `skip_thought_signature_validator`；同一步已有签名时，其余未签名调用保持空值。
   - 文本上的签名通过 `reasoning_details` 透传。

2. **GitHub Copilot `reasoning_opaque` 侧信道缓存（`copilot_opaque.go`）**
   - 任何不识别 `reasoning_opaque` 的下游客户端（包括 Anthropic Messages 客户端和普通 OpenAI 客户端）在多轮工具调用时都会丢失 Copilot 加密推理态。
   - Magpie 在 Copilot Chat 响应流外层包一层 `copilotOpaqueTap`，旁路读取 `reasoning_opaque` 和同 choice 的 `tool_calls[].id`，按 `(account, model_or_family, call_id)` 落盘保存（保留 14 天，单条上限 1 MiB）。
   - 下次请求发往 Copilot Chat 前，`withCopilotOpaque` 扫描每条带 `tool_calls` 且缺少 `reasoning_opaque` 的 `assistant` 消息，按 `call_id` 查表自动回注 `reasoning_opaque`。
   - **Gemini 4 家族共享**：`copilotGemini4Family` 把所有 `gemini-4-*`（如 `gemini-4-argon`、`gemini-4-carbon`、`gemini-4-hydrogen`、`gemini-4-neon`）映射到同一个命名空间 `family:gemini-4`，在同一账号下切换 Gemini 4 档位时仍能复用历史推理态。

3. **Schema 与字段兼容**
   - `geminiCamel` 递归将 snake_case 字段（如 `inline_data`、`system_instruction`）转为 camelCase，跳过 `args`、`response` 及 schema 键值。
   - `geminiSchemaShapes` 剔除布尔值 schema（`false` 删除，`true` 变为 `{}`）与 `x-*` 扩展键；`geminiToolTypes` 仅为 Vertex 风格 `parameters` 补齐缺失 `type`，不改动接受标准 JSON Schema 的 `parametersJsonSchema`。
   - `functionResponse` 缺失 ID 时，按工具名顺序匹配最早未应答的 `functionCall`；即使上游误标在 `model` role 下也会归并到 `user` 轮次。

---

### 3.2 OpenCode（`.referencce/opencode`）

OpenCode 在 `@opencode/ai` 中自研原生协议驱动，把 Google AI Studio、Vertex AI 与 GitHub Copilot 统一接入同一套协议抽象。

#### 核心文件
- `packages/ai/src/protocols/gemini.ts`：原生 Gemini 协议转换、SSE 流式解析与续传。
- `packages/ai/src/providers/google.ts` / `google-vertex.ts`：AI Studio 与 Vertex（OAuth / Express Mode）路由封装。
- `packages/ai/src/protocols/openai-chat.ts`：OpenAI Chat 兼容协议，含 `extra_content.google.thought_signature` 与 Copilot `reasoning_opaque`。
- `packages/ai/src/protocols/utils/tool-schema.ts` / `gemini-json-schema.ts`：Gemini JSON Schema 归一化。
- `packages/core/src/github-copilot/models.ts` / `plugin/provider/github-copilot.ts`：Copilot 端点路由与请求头。

#### 关键设计
1. **原生 Gemini 细节处理（`protocols/gemini.ts`）**
   - **思维配置**：接受 `thinkingBudget`、`thinkingLevel`、`includeThoughts`；启用思维时默认 `includeThoughts: true`，`thinkingBudget` 受 `maxTokens` 约束且下限为 512。
   - **签名存储与缺签兜底**：响应中 `thoughtSignature` 存入按 provider 命名空间隔离的 `providerMetadata`（AI Studio 用 `google`，Vertex 用 `vertex`），回放时挂回对应的 text、thought、media 与 `functionCall` part。当某条 assistant 消息中出现未签名的工具调用时，在首个未签名调用上注入 `skip_thought_signature_validator`。
   - **按代际区分行为**：
     - Gemini 1.x / 2.x 省略 `functionCall.id`；Gemini 3+ 保留 `id`。
     - Gemini 2.5 拒绝在 `functionResponse` 内嵌媒体，因此把工具返回的图片/文件拆到紧随其后的独立 `user` 消息；更新代际允许直接内嵌。
   - **流式续传**：当 SSE chunk 携带 `continuationToken` 且状态表示未完结时，传输层自动携带该 token 续发下一段请求。
   - **工具结果合并**：并行工具调用的多个 `functionResponse` 合并在同一条 `user` 消息的 `parts` 中；忽略空字符串 `text` part。

2. **跨网关生效的 Gemini Tool Schema 归一化（`gemini-json-schema.ts`）**
   - 只要模型 ID 包含 `gemini`，即使走 OpenAI 兼容端点或网关，也统一执行 `GeminiJsonSchema.normalize`：
     - 过滤 `required` 中未在 `properties` 声明的字段；
     - 将 Draft-04 布尔型 `exclusiveMinimum`/`exclusiveMaximum` 转为数值型；
     - 将元组风格的 `items`（数组）+ `additionalItems` 转为 `prefixItems` + `items`；
     - 切断不安全的递归 `$ref`；
     - 统一补齐顶层 `type: "object"` 并移除空结构占位。

3. **OpenAI Chat 兼容与 GitHub Copilot（`openai-chat.ts`、`github-copilot/models.ts`）**
   - `openai-chat.ts` 同时解析并回放两种 Gemini 推理态：
     - `tool_calls[].extra_content.google.thought_signature`（AI Studio OpenAI 兼容层）；
     - `reasoning_opaque` 与 `reasoning_text`（GitHub Copilot）。
   - GitHub Copilot 按 `/models` 返回的 `supported_endpoints` 动态决定每个模型走 `/responses` 还是 `/chat/completions`，因此 Gemini 模型自动走 `/chat/completions`，并携带 `x-initiator` 与 `Copilot-Vision-Request`。

---

### 3.3 Pi Agent（`.referencce/pi` + PR `earendil-works/pi#12614`）

Pi 的 `@mariozechner/pi-ai` 当前主线内置 `google-generative-ai`、`google-vertex` 与 `openai-completions`，PR `#12614` 新增 `google-interactions` 协议和 `google-ai-ultra` Provider（内置 `gemini-4-hydrogen`、`gemini-4-neon`、`gemini-4-carbon`、`gemini-3.5-flash-lite`）。

#### 核心文件
- `packages/ai/src/api/google-shared.ts`：`generateContent` 与 Vertex 共享的消息/工具/思维转换。
- `packages/ai/src/api/google-generative-ai.ts` / `google-vertex.ts`：基于 `@google/genai` 的原生流式实现。
- `packages/ai/src/api/openai-completions.ts` / `providers/github-copilot.ts`：Copilot 适配（`reasoning_opaque` 透传）。
- PR `#12614` 新增：`packages/ai/src/api/google-interactions.ts`、`google-interactions-errors.ts`、`catalog/providers/google-ai-ultra.ts`。

#### 关键设计
1. **原生 `generateContent` / Vertex（`google-shared.ts`）**
   - **`thinkingLevel` 与 `thinkingBudget` 分流**：`usesGoogleThinkingLevel` 按模型 ID 判断——Gemini 3 Pro/Flash、Gemini 4+、Gemma 4 使用离散枚举 `thinkingLevel`（`MINIMAL`/`LOW`/`MEDIUM`/`HIGH`/`XHIGH`）；Gemini 2.5 使用整数 `thinkingBudget`（默认 `-1` 动态，关闭时传 `0`）。Gemini 4 无法关闭思维，选择 `"off"` 时通过 `clampThinkingLevel` 钳位到最低可用档位（`low`）。
   - **区分 thought 与 signature**：`isThinkingPart` 严格检查 `part.thought === true`；`thoughtSignature` 可出现在任意 part（text、functionCall 等）上，流式后续 chunk 省略签名时用 `retainThoughtSignature` 保留。
   - **同模型签名校验**：仅当消息来源的 `(provider, model)` 与当前目标一致且签名为合法 base64 时才原样回放；空 text/thought part 若带签名则保留，避免丢签。跨模型切换时，`transformMessages` 剥离旧签名并将非空 thought 降级为普通文本。
   - **工具声明**：原生模式传 `parametersJsonSchema`（并将字符串/数字 `const` 重写为单元素 `enum`）；缺失或重复的 `functionCall.id` 合成 `<name>_<timestamp>_<counter>`。

2. **Google Interactions API（PR `#12614`，`google-interactions.ts`）**
   - **无状态全量步进请求**：`POST https://generativelanguage.googleapis.com/v1beta/interactions:createPerUserQuota`，固定 `store: false, stream: true`，整段历史编码为有序 `input` 步骤数组：
     ```json
     {
       "model": "gemini-4-neon",
       "store": false,
       "stream": true,
       "system_instruction": "...",
       "generation_config": {
         "thinking_level": "high",
         "thinking_summaries": "auto",
         "max_output_tokens": 65536
       },
       "tools": [{
         "type": "function",
         "name": "read_file",
         "description": "...",
         "parameters": { "type": "object", "properties": { "path": { "type": "string" } } }
       }],
       "input": [
         { "type": "user_input", "content": [{ "type": "text", "text": "Read a.py" }] },
         { "type": "thought", "signature": "c2lnbmF0dXJl", "summary": [{ "type": "text", "text": "Read the file first." }] },
         { "type": "function_call", "id": "call_1", "name": "read_file", "arguments": { "path": "a.py" } },
         { "type": "function_result", "call_id": "call_1", "name": "read_file", "result": "x = 1" }
       ]
     }
     ```
   - **跨模型工具调用签名兜底**：若当前 assistant 轮次切自其他模型（如从 Claude 切到 Gemini 4），`transformMessages` 会清掉旧签名；此时在第一个 `function_call` 前插入一条占位步骤，跳过校验：
     ```json
     { "type": "thought", "signature": "skip_thought_signature_validator" }
     ```
   - **流式状态机（`StepConverter`）**：按 `event.index` 追踪并发/有序步骤的生命周期：
     - `step.start`：创建 `thought`、`model_output` 或 `function_call` 块；
     - `step.delta`：处理 `text`、`thought_summary`、`thought_signature`（追加拼接）、`arguments_delta`（流式 JSON 参数）；
     - `step.stop`：关闭块并完成参数解析；
     - `interaction.completed`：提取 `usage` 和 `status`（`completed`→`stop`，`requires_action`→`toolUse`，`incomplete`→`length`）；若流在收到 `interaction.completed` 前断开，直接判错。
   - **配额与错误分类（`google-interactions-errors.ts`）**：兼容 JSON 对象、`google.rpc.Status` 数组和 SSE `event: error` 三种错误体。对 HTTP 429 细分三类：每分钟限流可重试；日配额耗尽（`QuotaFailure` 含 `PerDay` 或报错匹配日上限）与套餐不含该模型（`quotaValue == 0` 或 400 `not supported for per-user quota`）标记 `final: true` 立即失败。

3. **GitHub Copilot 适配（`openai-completions.ts`）**
   - `github-copilot` Provider 仅注册 `anthropic-messages`、`openai-completions` 和 `openai-responses`，Copilot 上的 Gemini 模型走 `openai-completions`，并在 `openai-completions.ts` 中原生透传 `reasoning_opaque`。

---

## 四、横向对比总表

| 能力项 | Magpie | OpenCode | Pi（主线 + PR `#12614`） | Copilot Chat 现状 |
| --- | --- | --- | --- | --- |
| 原生 `generateContent` / Vertex | 支持（双向网关） | 支持（客户端驱动） | 支持（客户端驱动） | 未接入 |
| Google Interactions API | 未支持 | 未支持 | PR `#12614` 新增 | 未接入 |
| Copilot `/chat/completions` Gemini | 支持（任意前端协议可转） | 支持（直连 `/chat/completions`） | 支持（直连 `/chat/completions`） | 原生聊天支持；Gateway 仅透传 `/chat/completions` |
| Claude Code (`/v1/messages`) → Copilot Chat | 支持 | —（OpenCode 自身即 Agent） | —（Pi 自身即 Agent） | **缺失**（仅支持 `/v1/messages` ↔ `/responses`） |
| Copilot `reasoning_opaque` 多轮保活 | 侧信道按 `call_id` 落盘回注，Gemini 4 家族共享 | `openai-chat.ts` 直接保存在消息态并回放 | `openai-completions.ts` 直接保存并回放 | 原生聊天在 `provider/request.go` 回传；Gateway 无跨协议保活 |
| AI Studio `thought_signature` 跨客户端 | `tool_call.id` 短引用携带 + 落盘 | `openai-chat.ts` 读写 `extra_content` | 原生/Interactions 走内部 `thinkingSignature` | 未接入 |
| `skip_thought_signature_validator` | 仅在无签名 step 补发 | 首个未签名 tool call 补发 | Interactions API 在无签名 `function_call` 前插 `thought` 步骤 | 未接入 |
| Gemini Tool Schema 归一化 | `geminiSchemaShapes` + `geminiToolTypes` | 按 `gemini` 模型 ID 全局启用 `GeminiJsonSchema.normalize` | `parametersJsonSchema` + `const`→`enum` | 未做 Gemini 专项清洗 |
| Gemini 4 思维档位约束 | 按上游/模型映射 | `variant.ts` 区分 `thinkingLevel` / `thinkingBudget` | `clampThinkingLevel`（Gemini 4 最低 `low`，无 `off`/`max`） | `catalog.go` 已解析 `reasoning_effort: [low, medium, high, xhigh]` |

---

## 五、对 Copilot Chat 的落地建议

### 5.1 让 Claude Code / Claude Desktop 在 Gateway 中使用 Copilot `gemini-4-neon`

当前阻塞点在 `localproxy` 和 `agentconfig` 两层，需成对补齐：

1. **新增 `/v1/messages` → `/chat/completions` 适配层（`internal/localproxy`）**
   - 放宽 `supportsMessages`（`internal/localproxy/models.go`）与 `agentconfig.Compatible`（`internal/agentconfig/config.go`），允许仅支持 `/chat/completions` 的模型进入 Claude Code / Claude Desktop 可选列表与 `/v1/models`。
   - 请求转换：
     - Anthropic `system`、`messages`（text / image / `tool_use` / `tool_result`）、`tools`、`tool_choice` 转为 `/chat/completions` 格式；
     - Anthropic `thinking` / `output_config.effort` 映射到 `reasoning_effort`，按 `model.ThinkingEfforts` 钳位（例如 Claude Code 发 `max` 时钳位到 `xhigh`，禁止发送 `none` 触发 400）；
     - 对 `max_tokens` 做好保底，避免推理 token 耗尽配额导致空正文截断；
     - 对 Gemini 模型执行工具 schema 归一化（清理未声明的 `required`、Draft-04 布尔边界、`prefixItems`、递归 `$ref`、顶层 `type: "object"`）。
   - 响应转换：
     - 将 `/chat/completions` 的 `reasoning_text` 映射为 Anthropic `thinking` 块，`content` 映射为 `text` 块，`tool_calls` 映射为 `tool_use` 块；当上游只返回 `reasoning_opaque` 而无 `reasoning_text` 时（如 1.4 节 Copilot CLI 实测所见），仍需生成承载 `signature` 的 `thinking` 块或写入侧信道缓存，防止签名丢失；
     - 将 `usage.prompt_tokens`、`completion_tokens`、`prompt_tokens_details.cached_tokens` 映射回 Anthropic `usage`。

2. **`reasoning_opaque` 在 Anthropic Messages 协议下的保活策略**
   - **主路径（无状态，复用现有模式）**：像 `internal/localproxy/messages_request.go` 对 Responses 推理项编码 `copilotchat-responses:` 那样，将 `reasoning_opaque` 编码进 Anthropic `thinking` 块的 `signature` 字段（例如 `copilotchat-chat:` 前缀）。Claude Code 会在下一轮把 `thinking` 块和 `signature` 原样发回，Gateway 解码后放回对应 `assistant` 消息的 `reasoning_opaque`。
   - **兜底路径（兼容丢弃 `thinking` 块的客户端）**：参考 Magpie `copilot_opaque.go`，按 `(providerAccountID, modelFamily, toolCallID)` 内存/本地缓存最近一段时间的 `reasoning_opaque`（Gemini 4 共享 `family:gemini-4`）；若回传请求中缺少 `thinking.signature`，按 `tool_use.id` 查表补回 `reasoning_opaque`。

### 5.2 后续接入直连 Google Provider（AI Studio / Vertex / Google AI Ultra）

- **AI Studio / Vertex AI**：采用 `generateContent` / `streamGenerateContent?alt=sse`，按模型代际区分 `thinkingLevel`（Gemini 3/4）与 `thinkingBudget`（Gemini 2.5），严格按 `thought === true` 拆分思维摘要与正文，并在 `functionCall` / 末尾 part 上保留 `thoughtSignature`；跨模型历史中的未签名工具调用注入 `skip_thought_signature_validator`。
- **Google AI Ultra 订阅**：参考 Pi PR `#12614`，采用 OAuth PKCE + DPoP 与 Interactions API（`interactions:createPerUserQuota`、`store: false`），用 `StepConverter` 消费 `step.*` SSE 事件，并按 `google.rpc.ErrorInfo` / `QuotaFailure` 区分分钟限流与日限额/套餐限制。
