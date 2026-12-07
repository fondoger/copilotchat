# GitHub Copilot `/interactions` 端点协议调研与实测

实测日期：2026-12-07。测试上游：`https://api.enterprise.githubcopilot.com`，客户端对比版本：`GitHub Copilot CLI 1.0.122-1`。

## 结论

- GitHub Copilot `/models` 已对 `gemini-4-neon` 声明 `supported_endpoints: ["/chat/completions", "/interactions"]`，目前全目录仅该模型开放 `/interactions`。
- GitHub Copilot CLI `1.0.122-1` 在默认与 `--experimental` 模式下访问上游 `gemini-4-neon` 时仍走 `/chat/completions`；环境变量仅在 BYOK（`COPILOT_PROVIDER_TYPE=google`）中提及 Google 原生 Interactions API。
- 上游 `POST /interactions` 实现 Google Stateless Interactions API，仅接受同步无状态请求（`store: false` 或省略 `store`），以扁平 `input[]` 步骤数组表示历史，流式输出 `step.*` SSE 事件并以 `interaction.completed` 收尾。
- 该端点支持 `thinking_summaries: "auto"` 返回思维摘要（`thought_summary`），并对多轮工具调用强制校验 `thought` 签名：缺签会在 SSE 流内返回 `event: error`，跨模型回放需插入 `skip_thought_signature_validator`。
- 多轮共享对话前缀时自动命中隐式缓存（实测命中 `34,696 / 36,778` token）；`usage.total_input_tokens` 包含缓存 token，`total_output_tokens` 不包含思维 token。

---

## 一、模型发现与支持范围

`GET /models` 返回的 `gemini-4-neon` 关键元数据：

```json
{
  "id": "gemini-4-neon",
  "name": "Gemini 4 Neon",
  "vendor": "Google",
  "supported_endpoints": ["/chat/completions", "/interactions"],
  "billing": {
    "token_prices": {
      "batch_size": 1000000,
      "default": { "input_price": 300, "cache_read_price": 15, "cache_write_price": 0, "output_price": 1500, "max_prompt_tokens": 200000 },
      "long_context": { "input_price": 300, "cache_read_price": 15, "cache_write_price": 0, "output_price": 1500, "max_prompt_tokens": 983040 }
    }
  },
  "capabilities": {
    "limits": {
      "max_context_window_tokens": 1048576,
      "max_output_tokens": 65536,
      "max_prompt_tokens": 983040,
      "vision": {
        "max_prompt_image_size": 3145728,
        "max_prompt_images": 10,
        "supported_media_types": ["image/jpeg", "image/png", "image/webp", "image/heic", "image/heif", "application/pdf"]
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

向未开放 `/interactions` 的模型（如 `gpt-5.3-codex`）发请求，直接返回 HTTP 400：

```json
{
  "error": {
    "code": 400,
    "message": "This model does not support /interactions.",
    "details": [{ "reason": "unsupported_api_for_model" }]
  }
}
```

---

## 二、请求协议

### 2.1 端点与无状态约束

- **路由**：`POST https://api.enterprise.githubcopilot.com/interactions`
- **请求头**：标准 Copilot Bearer Token、`Content-Type: application/json`、`Accept: text/event-stream`（流式）或 `application/json`（非流式）、`X-GitHub-Api-Version: 2026-08-01`、`X-Initiator: user | agent`。
- **无状态限制**：
  - `store: false` 或省略 `store` 均返回 HTTP 200，响应中的 `interaction.id` 恒为 `""`。
  - `store: true` 返回 HTTP 400：
    `Invalid stateless Interactions request: interactions supports only store=false synchronous model requests; stored history, agents, and background execution are not supported`（`reason: "invalid_value"`）。

### 2.2 完整请求体示例

```json
{
  "model": "gemini-4-neon",
  "store": false,
  "stream": true,
  "system_instruction": "Always use get_weather when asked about weather.",
  "generation_config": {
    "thinking_level": "medium",
    "thinking_summaries": "auto",
    "temperature": 1,
    "max_output_tokens": 4096,
    "tool_choice": "validated"
  },
  "tools": [
    {
      "type": "function",
      "name": "get_weather",
      "description": "Get current weather for a city.",
      "parameters": {
        "type": "object",
        "properties": { "city": { "type": "string" } },
        "required": ["city"]
      }
    }
  ],
  "input": [
    {
      "type": "user_input",
      "content": [{ "type": "text", "text": "What is the weather in Tokyo?" }]
    },
    {
      "type": "thought",
      "signature": "AY89a1/..."
    },
    {
      "type": "function_call",
      "id": "call_9510426197275723426",
      "name": "get_weather",
      "arguments": { "city": "Tokyo" }
    },
    {
      "type": "function_result",
      "call_id": "call_9510426197275723426",
      "name": "get_weather",
      "result": "{\"temp_c\":12,\"condition\":\"sunny\"}"
    }
  ]
}
```

### 2.3 `input` 形态与步骤类型

`input` 支持单轮纯文本字符串、内容块数组（如 `[{"type":"text","text":"..."}]`）以及多轮扁平步骤数组。传入 `role`/`content` 结构（如 `[{"role":"user","content":[...]}]`）会被拒绝，报 HTTP 400 `input item type is required`。

| 步骤 `type` | 必填 / 常用字段 | 实测说明 |
| --- | --- | --- |
| `user_input` | `content`: `[{"type":"text","text":"..."}, {"type":"image","mime_type":"image/png","data":"<base64>"}]` | 图片块不带 `Copilot-Vision-Request` 头同样通过，`input_tokens_by_modality` 单独上报 `image` token |
| `thought` | `signature`: string，可选 `summary`: `[{"type":"text","text":"..."}]` | 置于同轮 `model_output` 或 `function_call` 之前 |
| `model_output` | `content`: `[{"type":"text","text":"..."}]` | 表示模型历史文本回复 |
| `function_call` | `id`, `name`, `arguments`（JSON 对象） | `arguments` 必须为对象；传字符串或空值返回 HTTP 400 `function_call requires id, name, and object arguments` |
| `function_result` | `call_id`, `name`, `result`（字符串或内容块数组），可选 `is_error: true` | 字符串与 `[{"type":"text","text":"..."}]` 均实测通过 |

### 2.4 `generation_config` 参数边界

| 字段 | 实测值 | 结果与行为 |
| --- | --- | --- |
| `thinking_level` | `low` / `medium` / `high` / `xhigh` | 正常生效，`xhigh` 产生明显更长的推理与签名 |
| `thinking_level` | `minimal` | 通过 Copilot 网关校验，但在 SSE 流内返回 `event: error`：`Thinking level is unsupported: THINKING_LEVEL_MINIMAL` |
| `thinking_level` | `none` | 网关直接返回 HTTP 400：`Supported values: 'minimal', 'low', 'medium', 'high', 'xhigh'` |
| `thinking_summaries` | `"auto"` | 触发较深推理时下发 `thought_summary` delta（简短问答可能无摘要） |
| `thinking_summaries` | `"none"` | 不下发 `thought_summary`，仍返回 `thought_signature` 与 `total_thought_tokens` |
| `max_output_tokens` | `16`（短上限实测） | 额度由思维与正文共享；思维占满 16 token 时 `status: "incomplete"`，正文为空 |
| `temperature` / `top_p` / `stop_sequences` | `1` / `0.9` / `["STOP"]` | 均正常生效，命中 `stop_sequences` 时截断输出 |
| `tool_choice`（字符串） | `auto` / `any` / `none` / `validated` | 全部支持；`any` 强制工具调用（`status: "requires_action"`）；`none` 不将工具定义计入输入 token（88 → 40） |
| `tool_choice`（对象） | `{"allowed_tools":{"mode":"any"\|"validated","tools":["beta"]}}` | 正常生效，精确限定允许调用的工具子集 |
| `parallel_tool_calls` / `disable_parallel_tool_use` | `false` / `true`（顶层或 `generation_config`） | 均返回 HTTP 400 `Unknown parameter` |

Google 原生 Interactions API（`googleapis/python-genai`、`googleapis/js-genai` 的 `CreateModelInteractionParams`、`GenerationConfig`、`ToolChoiceConfig`）同样没有限制单轮并行工具调用的参数（`googleapis/python-genai#1831` 仍为 Open）。桥接层对客户端传入的 `disable_parallel_tool_use` 与 `parallel_tool_calls: false` 做忽略处理，保留请求可用性。

### 2.5 Tool Retrieval（`tool_search` / `defer_loading`）实测

Google Gemini Interactions API（`v1beta` Preview）提供服务端（`{"type":"tool_search"}` + `defer_loading: true`）与客户端（`{"type":"tool_search","execution":"client",...}`）两种 Tool Retrieval 模式，但 GitHub Copilot `/interactions` 网关目前拦截了相关类型：

| 实测请求 | HTTP | 响应错误 |
| --- | --- | --- |
| `tools: [{"type":"tool_search"}, {"type":"function",...,"defer_loading":true}]` | 400 | Copilot 网关拦截：`Invalid stateless Interactions request: processing Interactions tool 0: unsupported tool type "tool_search"` |
| `tools: [{"type":"tool_search","execution":"client","name":"ToolSearch",...}]` | 400 | Copilot 网关拦截：`Invalid stateless Interactions request: processing Interactions tool 0: unsupported tool type "tool_search"` |
| `tools: [{"type":"function",...,"defer_loading":true}]`（不含 `tool_search`） | 400 | 透传至 Google 后端，返回：`tool_search tool must be specified when using defer_loading.` |
| `function_result.result: [{"type":"function","name":"get_weather",...}]` | 400 | Copilot 网关拦截：`Invalid stateless Interactions request: unsupported content type "function"` |

GitHub Copilot `/interactions` 网关开放 `tool_search` 工具类型与 `function` 结果块前，延迟加载工具仍需在本地网关通过固定分发工具实现。

---

## 三、响应格式与流式状态机

### 3.1 非流式响应（`stream: false`）

```json
{
  "status": "completed",
  "model": "gemini-4-neon",
  "steps": [
    { "type": "thought", "signature": "AY89a1/..." },
    { "type": "model_output", "content": [{ "type": "text", "text": "OK." }] }
  ],
  "usage": {
    "total_input_tokens": 38,
    "total_output_tokens": 3,
    "total_thought_tokens": 14,
    "total_tool_use_tokens": 0,
    "total_tokens": 55,
    "input_tokens_by_modality": [{ "modality": "text", "tokens": 38 }],
    "output_tokens_by_modality": [{ "modality": "text", "tokens": 3 }],
    "initial_input_tokens": 38
  },
  "copilot_usage": {
    "token_details": [
      { "batch_size": 1000000, "cost_per_batch": 300000000000, "model": "gemini-4-neon", "token_count": 38, "token_type": "input" },
      { "batch_size": 1000000, "cost_per_batch": 15000000000, "model": "gemini-4-neon", "token_count": 0, "token_type": "cache_read" },
      { "batch_size": 1000000, "cost_per_batch": 0, "model": "gemini-4-neon", "token_count": 0, "token_type": "cache_write" },
      { "batch_size": 1000000, "cost_per_batch": 1500000000000, "model": "gemini-4-neon", "token_count": 17, "token_type": "output" }
    ],
    "total_nano_aiu": 36900000
  },
  "role": "model",
  "created": "2026-12-07T10:32:23Z",
  "updated": "2026-12-07T10:32:23Z",
  "service_tier": "standard",
  "object": "interaction"
}
```

### 3.2 流式 SSE 事件序列（`stream: true`）

单次正常响应的事件顺序为：
`interaction.created` → `interaction.status_update` → 若干组 `step.start` / `step.delta` / `step.stop`（按 `index` 关联） → `interaction.completed` → `event: done`（`data: [DONE]`）。

实测工具调用与思维摘要关键事件片段：

```text
event: step.start
data: {"event_type":"step.start","index":0,"step":{"type":"thought"}}

event: step.delta
data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"**Calculating the multiplication**\n\n..."}}}

event: step.delta
data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"AY89a1/..."}}

event: step.stop
data: {"event_type":"step.stop","index":0}

event: step.start
data: {"event_type":"step.start","index":1,"step":{"type":"function_call","id":"call_14167060451748524965","name":"get_weather","arguments":{}}}

event: step.delta
data: {"event_type":"step.delta","index":1,"delta":{"type":"arguments_delta","arguments":"{\"city\":\"Tokyo\"}"}}

event: step.stop
data: {"event_type":"step.stop","index":1}

event: interaction.completed
data: {"event_type":"interaction.completed","interaction":{"id":"","status":"requires_action","model":"gemini-4-neon","usage":{...},"service_tier":"standard","object":"interaction"},"copilot_usage":{...}}

event: done
data: [DONE]
```

文本输出步骤对应 `step.start` `{type: "model_output"}` 与 `step.delta` `{type: "text", text: "..."}`。`thought_signature` 与 `arguments_delta` 均按字符串顺序拼接，在 `step.stop` 时解析完整参数 JSON。

### 3.3 终态状态与错误处理

`interaction.completed` 中的 `interaction.status` 映射：

| `interaction.status` | 语义 |
| --- | --- |
| `completed` | 正常结束（`stop` / `end_turn`） |
| `requires_action` | 产生工具调用，等待 `function_result`（`tool_use`） |
| `incomplete` | 达到 `max_output_tokens` 上限截断（`max_tokens`） |

若连接在收到 `interaction.completed` 前结束，应按流中断报错处理。

错误分两层出现：
1. **同步 HTTP 400**：请求解码失败、参数值非法（如 `store: true`、`thinking_level: "none"`）或模型不支持 `/interactions`。
2. **HTTP 200 流内 `event: error`**：后端校验失败（如 `thinking_level: "minimal"`、工具调用缺少 `thought` 签名），载荷格式为：
   ```json
   {"event_type":"error","error":{"code":"invalid_request","message":"..."}}
   ```

---

## 四、多轮思维签名与前缀缓存实测

### 4.1 思维签名回放规则

#### 纯文本多轮（`user_input` → `model_output` → `user_input`）

首轮 `total_thought_tokens: 26`。第二轮回传对照：

| 第二轮 `input[]` 写法 | HTTP | `total_input_tokens` | 行为 |
| --- | --- | --- | --- |
| 保留首轮 `thought`（含 `signature`）+ `model_output` | 200 | `102` | 还原首轮思维态 |
| 省略 `thought`，仅传 `model_output` | 200 | `72` | 正常回复，丢弃首轮思维态 |

#### 工具调用多轮（`function_call` + `function_result`）

首轮触发 `get_weather(city="Tokyo")` 返回 564 字节 `thought_signature`。第二轮回传对照：

| 第二轮 `function_call` 之前 | HTTP | `total_input_tokens` | `total_thought_tokens` | 行为 |
| --- | --- | --- | --- | --- |
| 原样回传 `{type:"thought", signature:"<首轮签名>"}` | 200 | `215` | `33` | 还原首轮思维态，继续推理并回复 |
| 省略 `thought` 步骤 | 200（流内失败） | — | — | 返回 `event: error`：`Function call is missing a thought_signature in functionCall parts.` |
| 插入 `{type:"thought", signature:"skip_thought_signature_validator"}` | 200 | `155` | `0` | 跳过校验并正常回复，首轮思维态丢失 |

同一模型多轮对话必须原样保留 `thought.signature`；跨模型切换（如从 Claude 切至 Gemini 4）且历史中存在无原生签名的工具调用时，在对应轮次首个 `function_call` 前插入 `{"type":"thought","signature":"skip_thought_signature_validator"}`。

### 4.2 隐式前缀缓存与用量口径

构造约 36.7k token 的对话历史连续发两轮请求（共享 `X-Client-Session-Id` 与 `X-Interaction-Id`），实测结果：

| 轮次 | `total_input_tokens` | `total_cached_tokens` | `copilot_usage` `input` / `cache_read` / `output` | `total_nano_aiu` |
| --- | --- | --- | --- | --- |
| Turn 1 | `36,753` | 未出现（`0`） | `36,753` / `0` / `102` | `11,178,900,000` |
| Turn 2 | `36,778` | `34,696`（94.3%） | `2,082` / `34,696` / `141` | `1,356,540,000` |

用量换算公式：
- `uncached_input` = `total_input_tokens - total_cached_tokens`（与 `copilot_usage` 中 `token_type: "input"` 一致）；
- `billed_output` = `total_output_tokens + total_thought_tokens`（与 `copilot_usage` 中 `token_type: "output"` 一致）；
- `total_tokens` = `total_input_tokens + total_output_tokens + total_thought_tokens`。

#### `system_instruction`、`tools` 与 `input[]` 缓存对照实测

用独立随机前缀隔离各组缓存，对比指令放置位置与局部变更对命中的影响（每组首轮预热后间隔 2 秒发起对照请求）：

| 对照场景 | `total_input_tokens` | `total_cached_tokens` | 命中率 | 未命中 |
| --- | ---: | ---: | ---: | ---: |
| ~22k `system_instruction` + ~22k `input[0]`，追加一轮 | `44,261` | `42,186` | `95.3%` | `2,075` |
| 无 `system_instruction`，~22k `input[0]` + ~22k `input[1]`，追加一轮 | `44,256` | `42,181` | `95.3%` | `2,075` |
| ~38.6k `system_instruction` + 短 `user_input`，单轮原样重放 | `38,602` | `36,553` | `94.7%` | `2,049` |
| ~37k `system_instruction`，单轮更换短 `user_input`（同/新会话 ID） | `37,000` | `0` | `0.0%` | `37,000` |
| ~37k `input[0]`，单轮更换 `input[1]`（同/新会话 ID） | `36,995` | `0` | `0.0%` | `36,995` |
| ~38.6k `system_instruction` + 多轮历史，新会话 ID 仅改末轮 `user_input` | `38,618` | `36,569` | `94.7%` | `2,049` |
| ~38.6k `input[0]` + 多轮历史，新会话 ID 仅改末轮 `user_input` | `38,613` | `36,564` | `94.7%` | `2,049` |
| 保持 ~42k `tools` 与多轮历史，改 ~3k `system_instruction` | `44,974` | `0` | `0.0%` | `44,974` |
| 保持 ~42k `tools`、`system_instruction` 与历史，改 ~3k `input[0]` | `44,973` | `0` | `0.0%` | `44,973` |
| 保持 ~40k `system_instruction` 与多轮历史，改 ~1.5k `tools` | `42,540` | `0` | `0.0%` | `42,540` |

实测规律：
- `system_instruction` 完整参与隐式缓存，与 `input[0]` 的命中率和未命中 token 数一致（单次命中固定保留约 `2,049` token 的尾部块对齐未命中）。
- `tools`、`system_instruction` 与首轮 `user_input` 三者保持不变时命中缓存，且跨 `X-Client-Session-Id` 生效；三者中任意一项变动都会使整段缓存归零。
- 多轮对话中途出现的 `system`/`developer` 指令应留在 `input[]` 原位，避免改写 `system_instruction` 导致整段前缀失效；位于首轮之前的指令提入 `system_instruction` 与留在 `input[0]` 缓存效果一致。

---

## 五、Copilot Chat 接入参考

结合当前仓库结构（`internal/provider` 与 `internal/localproxy`）以及 Pi（PR `earendil-works/pi#12614`）的 `StepConverter` 实践，接入 `/interactions` 需覆盖以下映射点：

1. **端点选择**：按 `/models` 返回的 `supported_endpoints` 判断是否支持 `/interactions`。`gemini-4-neon` 同时声明 `/chat/completions` 与 `/interactions`，优先走 `/interactions` 可获得 `thought_summary` 流式思维摘要、对象形态 `allowed_tools` 精确工具约束与显式缺签报错。
2. **Anthropic `/v1/messages` ↔ `/interactions` 映射**：
   - `system` → `system_instruction`；
   - `messages` 扁平化为 `input[]`：`user` → `user_input`，`assistant` 的 `thinking` → `thought`、`text` → `model_output`、`tool_use` → `function_call`，`tool_result` → `function_result`；
   - `thinking.signature` 存入带协议前缀的 `thought_signature`（与 `internal/localproxy/messages_request.go` 现有 `copilotchat-responses:` 做法一致）；回放时仅当同模型前缀匹配才还原真实签名，遇到无原生签名的 `tool_use` 轮次自动补发 `{"type":"thought","signature":"skip_thought_signature_validator"}`；
   - `output_config.effort` / `thinking` 映射至 `generation_config.thinking_level` 并钳位至 `model.ThinkingEfforts`（`low` / `medium` / `high` / `xhigh`），固定附带 `thinking_summaries: "auto"`；
   - `tool_choice: {type:"tool", name:"X"}` 直接映射为 `{"allowed_tools":{"mode":"any","tools":["X"]}}`；
   - SSE 状态机按 `index` 维护 `thought` → `thinking`、`model_output` → `text`、`function_call` → `tool_use` 块，并在 `interaction.completed` 时将 `total_input_tokens - total_cached_tokens` 映射为 Anthropic `input_tokens`、`total_cached_tokens` 映射为 `cache_read_input_tokens`、`total_output_tokens + total_thought_tokens` 映射为 `output_tokens`。
3. **流内错误兜底**：HTTP 200 后首个实质步骤到来前可能收到 `event: error`，需在首块发射前识别并按上游错误透出，避免将空响应误判为正常结束。
