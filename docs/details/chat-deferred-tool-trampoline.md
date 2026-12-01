# Chat Completions 桥接的延迟工具固定分发（Trampoline Tool）

面向仅提供 `/chat/completions` 的上游模型（如 GitHub Copilot 的 `gemini-4-neon`），网关在 Anthropic Messages → Chat Completions 和 OpenAI Responses → Chat Completions 两条桥接路径中引入固定分发工具 `invoke_deferred_tool`，使客户端的动态工具发现保持顶层 `tools` 字节级不变，避免上游隐式前缀缓存失效。

## 一、背景与根因

Chat Completions 上游缺少原生的动态工具加载语法（Anthropic 的 `tool_reference` / `tool_addition`，OpenAI Responses 的 `tool_search_output` / `additional_tools`）。如果网关在发现新工具时把它的定义追加到顶层 `tools` 数组，上游隐式前缀缓存会在下一轮请求中整体失效。

在 GitHub Copilot `gemini-4-neon` 的对照测试中（详见 `#7`），约 39.7k tokens 的固定工具表可达到 94.80% 的缓存命中率；向顶层 `tools` 中间插入或末尾追加任意一个工具后，紧接着的一轮请求 `cached_tokens` 立即降为 0。

固定分发方案将顶层 `tools` 锁定为「直接工具 + 搜索入口 + 单个固定分发工具」。动态发现的延迟工具始终保留在对话历史中按文本展开，模型通过调用分发工具执行它们，网关在响应侧透明解包为客户端期望的真实工具调用，在后续历史回放时再重新包装。

## 二、激活条件与命名规则

网关仅在请求存在动态工具发现特征时启用分发工具，普通请求完全透传原有工具表：

| 桥接路径 | 激活条件（满足任意一项） |
| --- | --- |
| Messages → Chat (`chat_messages.go`) | `tools` 中包含符合 Claude Code SDK 契约的客户端 `ToolSearch`（`type` 为空或 `custom`、`name == "ToolSearch"`、对象参数含必填字符串 `query`）；或任意工具声明了 `defer_loading: true`；或 `messages` 中存在 `role: "system"` 的 `tool_addition` 块 |
| Responses → Chat (`tool_search.go` + `chat_responses.go`) | `tools` 中包含 `type: "tool_search"`；或任意顶层/命名空间内工具声明了 `defer_loading: true` |

若会话首轮没有 `ToolSearch` 也没有 `defer_loading: true`，仅在后续轮次通过 `tool_addition` 中途加入工具，分发工具会在首次出现 `tool_addition` 那一轮追加到顶层 `tools`（带来一次性的首轮追加），之后的轮次与后续 `tool_addition` 保持顶层 `tools` 不变。当 Responses 客户端移除 `tool_search` 且不再声明 `defer_loading` 工具（例如 compaction 摘要请求）时，网关不启用分发工具，历史 `tool_search_output` 按纯文本摘要回放。

### 顶层工具表构成

激活后，网关发往上游的顶层 `tools` 固定由以下内容按顺序组成：

1. 客户端声明的非延迟直接工具（含搜索入口工具 `ToolSearch` 或 `tool_search` 的别名 `cc_tool_<hash>`），排除 `DeferredToolPlaceholder`。
2. 追加在数组末尾的单个固定分发工具。

所有 `defer_loading: true` 工具、通过 `tool_reference` / `tool_search_output` 加载的工具以及通过 `tool_addition` 中途加入的工具，均留在对话历史中展开，不进入顶层 `tools`。

### 分发工具命名与冲突避让

分发工具名称仅根据**非延迟的顶层直接工具集合**决定，确保同一会话从首轮到后续轮次名称恒定：

1. 默认使用 `invoke_deferred_tool`。
2. 若顶层直接工具已占用 `invoke_deferred_tool`，改用 `cc_invoke_deferred_tool`。
3. 若仍冲突，依次尝试 `cc_invoke_deferred_tool_2`、`cc_invoke_deferred_tool_3`……

## 三、固定分发工具定义与 Prompt 原文

以下声明与文本模板对应 `internal/localproxy/chat_trampoline.go` 中的实际常量和格式化输出。

### 1. 顶层工具声明

```json
{
  "type": "function",
  "function": {
    "name": "invoke_deferred_tool",
    "description": "Invoke a dynamically loaded tool whose definition appeared in conversation history (for example via tool search results or mid-conversation tool additions). Call tools already listed in the top-level tool list directly.",
    "parameters": {
      "type": "object",
      "properties": {
        "name": {
          "type": "string",
          "description": "Exact name of the dynamically loaded tool to invoke."
        },
        "arguments": {
          "type": "object",
          "description": "JSON object of arguments matching the target tool's parameter schema. Use {} when the tool takes no arguments.",
          "additionalProperties": true
        }
      },
      "required": ["name", "arguments"]
    }
  }
}
```

### 2. 首次发现延迟工具的内联展开 Prompt

当某个延迟工具在历史中首次出现（Messages 的 `tool_reference`、`tool_addition`，或 Responses 的 `tool_search_output`）时，网关在该消息原位展开其规范化 schema 与调用说明。

无 namespace 工具（Messages 所有延迟工具，以及 Responses 无 namespace 工具）：

```text
Loaded deferred tool "<name>".
This tool is not declared in the top-level tool list. To call it, invoke the "<trampolineName>" tool with:
{"name": "<name>", "arguments": { ... }}
Schema:
<compact JSON>
```

带 namespace 工具（Responses 的 `namespace` 内工具，`<name>` 为其哈希别名 `cc_tool_<hash>`）：

```text
Loaded deferred tool "<alias>" (namespace "<namespace>", tool "<originalName>").
This tool is not declared in the top-level tool list. To call it, invoke the "<trampolineName>" tool with:
{"name": "<alias>", "arguments": { ... }}
Schema:
<compact JSON>
```

其中 `<compact JSON>` 由确定性结构体 `chatTrampolineInlineSpec` 序列化生成，顶层键顺序固定为 `name`、`description`（非空时输出）、`parameters`、`strict`（为 `true` 时输出）：

- `parameters` 经过与顶层工具一致的 `normalizeChatToolSchema` 规范化（裁剪未声明在 `properties` 中的 `required` 字段、转换联合类型与 Draft-04 边界等），并保留 `json.Number` 数值精度；`strict: true` 字段保留在内联 JSON 中供模型遵循，外层分发工具的 `arguments` 为开放对象，由客户端在执行前校验目标参数。
- Responses 的 `custom` 工具通过 `customToolSchemaAndDescription` 转为 `{"input": "..."}` 对象 schema，保留其格式/语法说明。

### 3. 同一延迟工具被重复引用时的精简提醒

同一延迟工具在后续轮次再次出现在 `tool_reference` 或 `tool_search_output` 中且规范化后的定义 JSON 与上次完全一致时，原有历史中的首次展开保持不变，新位置输出单行提醒：

```text
Deferred tool "<name>" is already loaded above. Invoke it via "<trampolineName>" with {"name": "<name>", "arguments": { ... }}.
```

若该工具重新发现时的参数或描述发生变化，网关在新位置重新展开更新后的完整 schema。

若 `tool_reference` 指向非延迟的直接工具，Messages 桥接输出 `Loaded tool: <name>`；Responses 的 `tool_search_output` 指向直接工具时输出 `Tool "<alias>" is already available directly in the top-level tool list.`。

### 4. `tool_choice` 指定延迟工具时的末尾引导

当客户端显式通过 `tool_choice` 强制调用某个已加载的延迟工具时：

1. 上游 `tool_choice` 改写为 `{"type": "function", "function": {"name": "<trampolineName>"}}`，并在分发状态中记录强制目标名。
2. 在上游 `messages` 数组末尾追加一条 `role: "system"` 消息（位于历史之后，不影响已有前缀，也不会被客户端持久化回后续轮次）：

```text
Required next tool call: invoke "<targetName>" using the "<trampolineName>" tool with {"name": "<targetName>", "arguments": { ... }}.
```

3. 响应解包时校验模型通过分发工具调用的目标名与强制目标一致，不一致时返回错误。

若 `tool_choice` 指向尚未加载或不存在的延迟工具，请求直接返回 400 错误。

### 5. 延迟工具调用报错时的 Schema 提醒（Anthropic Messages）

在长对话中，延迟工具的首次内联定义可能距当前轮次很远；当客户端校验或执行该延迟工具失败并返回 `tool_result`（`is_error: true`）时，网关会在该错误结果末尾被动附带该工具当时生效的 schema 参考，便于模型在决定重试时直接核对参数：

```text
Deferred tool "<name>" schema reference: if retrying, verify arguments against this schema and invoke via "<trampolineName>" with {"name": "<name>", "arguments": { ... }}.
Schema:
<compact JSON>
```

若该工具的规范化定义 JSON 超过 16 KiB，为避免大 schema 在多次重试中撑爆上下文窗口，仅附带单行提示：

```text
Deferred tool "<name>" schema reference: if retrying, verify arguments against its schema loaded earlier and invoke via "<trampolineName>" with {"name": "<name>", "arguments": { ... }}.
```

触发与格式规则：

- 回放 `assistant` 的 `tool_use` 时，若该调用经分发工具包装，则按 `tool_use.id` 快照当时已展开的规范化定义（`t.expanded[name]`）；遇到同名 `id` 的直接工具或消费完对应的 `tool_result` 后即移除记录。这使同一批并行 `tool_result` 的顺序和跨轮 `id` 复用都不会串用或泄漏尚未加载的定义。
- 仅当 `tool_result` 带 `is_error: true` 且该调用在发出时已存在已展开定义（经 `tool_reference` 或 `tool_addition` 加载）时触发；同一条 `user` 消息内多个相同 `(name, schema)` 的并行失败仅在首次报错处展开一次。
- `tool_result.content` 为字符串时，在 `[Tool error]\n<content>` 后以 `\n\n` 拼接提醒文本（`<content>` 为空串时输出 `[Tool error]\n\n<reminder>`）；为内容块数组（含多模态图片等）时，作为末尾的 `text` 块追加。
- 提醒内容仅依赖调用发生前的历史状态且确定性生成，后续轮次的 Prompt Cache 前缀保持字节一致。
- 未加载的延迟工具、直接工具以及成功返回（`is_error` 为 `false` 或省略）的 `tool_result` 均不附加提醒。
- OpenAI Responses 协议的 `function_call_output` / `custom_tool_call_output` 在传输层没有 `is_error` 字段，因此该机制仅作用于 Anthropic Messages 桥接路径。

## 四、请求与响应的完整往返流程

### 1. Anthropic Messages → Chat Completions（Claude Code）

1. **首轮（发现前）**：顶层 `tools` 含 `[直接工具..., ToolSearch, invoke_deferred_tool]`，所有 `defer_loading: true` 工具被隐藏。
2. **发现轮（`ToolSearch` 返回 `tool_reference`）**：顶层 `tools` 与首轮字节级一致。`tool_result` 中的 `tool_reference` 原位替换为「首次发现内联展开 Prompt」。中途由 `role: "system"` 发来的 `tool_addition` 同样在原位展开为该 `system` 消息的文本内容。
3. **模型调用与响应解包**：模型输出 `invoke_deferred_tool({"name": "SendMessage", "arguments": {"recipient": "alice", "body": "hi"}})`。
   - **非流式**：网关解析外层 JSON，直接向客户端返回 `tool_use(name: "SendMessage", input: {"recipient": "alice", "body": "hi"})`。
   - **流式（SSE）**：流式状态机识别到工具名为 `invoke_deferred_tool` 时，缓冲该工具调用（以及排在其后的并行工具调用，以保持上游索引顺序），待参数完整后在 `finish()` 阶段解包并发出标准 `content_block_start` / `input_json_delta` / `content_block_stop`。排在分发工具之前的直接工具继续实时逐块流式输出。
4. **后续历史回放**：客户端在下一轮历史中回传解包后的 `tool_use(name: "SendMessage", ...)`。网关发现 `SendMessage` 不在直接工具集合中，自动将其重包装为 `invoke_deferred_tool({"name":"SendMessage","arguments":{...}})`（`name` 字段在前，保留 `json.Number` 精度），使模型看到的对话历史与自身上一轮实际发出的工具调用完全一致。若该调用的 `tool_result` 携带 `is_error: true`，网关在该条 `tool` 消息末尾附带第 3.5 节的 schema 提醒。

### 2. OpenAI Responses → Chat Completions（Codex）

1. **首轮（发现前）**：`normalizeResponsesTools` 将 `tool_search` 降级为直接函数 `cc_tool_<hash>`，并在顶层 `tools` 末尾固定追加 `invoke_deferred_tool`。
2. **发现轮（`tool_search_output`）**：顶层 `tools` 保持不变。`tool_search_output` 转为 `function_call_output`，内容为本次命中工具的内联展开 Prompt（多工具以空行分隔；空结果保持 `Tools loaded by client search: []`）。
3. **模型调用与响应解包**：`chatResponsesStream` 将分发工具视为需缓冲解析的工具，在 `chatToolToResponseItem` 中先解包外层 `invoke_deferred_tool`，再交给既有管线处理：
   - 延迟 `custom` 工具从 `{"input": "..."}` 还原为 `custom_tool_call`。
   - 带 `namespace` 的延迟工具通过 `restoreToolItem` 将 `cc_tool_<hash>` 还原为原始 `name` 与 `namespace`。
4. **后续历史回放**：历史中的延迟 `function_call` 重包装为 `invoke_deferred_tool({"name": "<alias>", "arguments": <args>})`；延迟 `custom_tool_call` 重包装为 `invoke_deferred_tool({"name": "<alias>", "arguments": {"input": "<raw>"}})`，并继续与客户端回传的 `custom_tool_call_output` 配对。

## 五、边界情况处理

| 场景 | 处理方式 |
| --- | --- |
| 模型省略 `arguments` 或传入 `null` / 空字符串 | 视为 `{}` |
| 模型把 `arguments` 双重编码为 JSON 字符串 | 自动二次解码为 JSON 对象 |
| 模型省略 `arguments` 键、把目标参数直接拍平在与 `name` 同级 | 收集除 `name` 外的其余键作为目标参数对象 |
| 模型通过 `invoke_deferred_tool` 调用了某个直接工具 | 正常解包为该直接工具调用，避免中断会话 |
| 模型尝试递归调用 `invoke_deferred_tool` 自身（且不存在同名延迟工具） | 拒绝该调用（非截断场景返回 502 / SSE error） |
| 输出达到上限（`finish_reason == "length"`）导致分发工具 JSON 被截断 | 丢弃未完成的未发布分发调用，按 `max_tokens` / `incomplete` 正常收尾 |

## 六、端到端实测记录

2026-12-01 通过本分支编译的临时 `localproxy.Server` 实例直连 GitHub Copilot `gemini-4-neon`（`/chat/completions`），在 16 个常驻工具 + 长系统提示词（约 17k–19k prompt tokens）的条件下验证了完整 4 轮往返：

### Anthropic `/v1/messages`（Claude Code 路径）

| 轮次 | 请求阶段 | Prompt 总 Tokens | 缓存命中 Tokens | 缓存命中率 | 客户端收到的结果 |
| --- | --- | ---: | ---: | ---: | --- |
| A1 | 首轮预热（16 直接工具 + `ToolSearch` + 延迟 `SendMessage`） | 18,481 | 0 | 0.00% | `text: "READY"` |
| A2 | 触发搜索 `SendMessage` | 18,958 | 16,424 | 86.63% | `tool_use: ToolSearch({"query":"SendMessage"})` |
| A3 | 返回 `tool_reference("SendMessage")` | 18,746 | 16,424 | **87.61%** | `tool_use: SendMessage({"body":"hello","priority":3,"recipient":"alice"})` |
| A4 | 回放 `SendMessage` 调用与结果 | 18,864 | 16,697 | **88.51%** | 文本确认 `msg-42` |

### OpenAI `/responses`（Codex 路径，含 `namespace`）

| 轮次 | 请求阶段 | Prompt 总 Tokens | 缓存命中 Tokens | 缓存命中率 | 客户端收到的结果 |
| --- | --- | ---: | ---: | ---: | --- |
| B1 | 首轮预热（16 直接工具 + `tool_search`） | 17,308 | 8,192 | 47.33% | `text: "READY"` |
| B2 | 触发搜索 `crm` | 17,378 | 15,251 | 87.76% | `tool_search_call({"query":"crm"})` |
| B3 | 返回 `tool_search_output`（`crm.lookup_customer`） | 17,854 | 15,329 | **85.86%** | `function_call: crm.lookup_customer({"customer_id":"cust-77"})` |
| B4 | 回放 `crm.lookup_customer` 调用与结果 | 18,090 | 15,805 | **87.37%** | 文本返回客户记录 |

动态加载延迟工具当轮（A3、B3）缓存命中率保持在 85.86%–87.61%，后续回放轮（A4、B4）继续上升至 87.37%–88.51%，未出现顶层工具表变动导致的缓存归零。
