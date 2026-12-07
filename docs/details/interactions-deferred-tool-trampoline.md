# Interactions 桥接的延迟工具固定分发（Trampoline Tool）

面向支持 `/interactions` 的上游模型（如 GitHub Copilot 的 `gemini-4-neon`），网关在 Anthropic Messages → Interactions 和 OpenAI Responses → Interactions 两条桥接路径中引入固定分发工具 `invoke_deferred_tool`，使客户端的动态工具发现保持顶层 `tools` 字节级不变，保留上游隐式前缀缓存。

## 一、背景

Google 原生 Gemini Interactions API（`v1beta` Preview）虽已推出 Tool Retrieval（`tool_search` / `defer_loading: true`），但 GitHub Copilot `/interactions` 网关当前仅放行 `type: "function"` 工具，会直接以 HTTP 400 拒绝 `type: "tool_search"` 与 `function_result.result` 中的 `type: "function"` 块（实测记录见 `docs/exploration/20261207-github-copilot-interactions-api.md` 第 2.5 节）。向顶层 `tools` 追加新工具会改变对话历史之前的公共前缀，导致隐式前缀缓存失效。

固定分发方案将顶层 `tools` 锁定为「直接工具 + 搜索入口 + 单个固定分发工具」。动态发现的延迟工具保留在 `input[]` 历史中原位展开，模型通过调用分发工具执行它们，网关在响应侧解包为客户端期望的真实工具调用，在后续历史回放时重新包装。

## 二、激活条件与命名规则

网关在请求存在动态工具发现特征时启用分发工具，普通请求直接透传原有工具表：

| 桥接路径 | 激活条件（满足任意一项） |
| --- | --- |
| Messages → Interactions (`interactions_messages.go`) | `tools` 中包含符合 Claude Code SDK 契约的客户端 `ToolSearch`（`type` 为空或 `custom`、`name == "ToolSearch"`、对象参数含必填字符串 `query`）；或任意工具声明了 `defer_loading: true`；或 `messages` 中存在 `role: "system"` 的 `tool_addition` 块 |
| Responses → Interactions (`tool_search.go` + `interactions_responses.go`) | `tools` 中包含 `type: "tool_search"`；或任意顶层/命名空间内工具声明了 `defer_loading: true` |

激活后，顶层 `tools` 按顺序由「客户端直接工具（含搜索入口，排除 `DeferredToolPlaceholder` 与 `defer_loading: true`）」和末尾的单个固定分发工具组成。

分发工具名称仅由非延迟顶层直接工具集合决定：默认 `invoke_deferred_tool`；冲突时依次选用 `cc_invoke_deferred_tool`、`cc_invoke_deferred_tool_2`……

## 三、工具定义与 Prompt

常量与模板定义在 `internal/localproxy/interactions_trampoline.go`。

### 1. 顶层工具声明

```json
{
  "type": "function",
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
```

### 2. 首次发现与重复引用

无 namespace 工具首次出现在 `tool_reference`、`tool_addition` 或 `tool_search_output` 时，在原位展开：

```text
Loaded deferred tool "<name>".
This tool is not declared in the top-level tool list. To call it, invoke the "<trampolineName>" tool with:
{"name": "<name>", "arguments": { ... }}
Schema:
<compact JSON>
```

带 namespace 工具（Responses 的 `namespace` 内工具，`<name>` 为哈希别名 `cc_tool_<hash>`）的首行格式为：

```text
Loaded deferred tool "<alias>" (namespace "<namespace>", tool "<originalName>").
```

同一延迟工具再次出现且规范化后的定义 JSON 与上次一致时，原位输出单行提醒：

```text
Deferred tool "<name>" is already loaded above. Invoke it via "<trampolineName>" with {"name": "<name>", "arguments": { ... }}.
```

### 3. `tool_choice` 指定延迟工具

当客户端通过 `tool_choice` 指定已加载的延迟工具时：

1. 上游 `generation_config.tool_choice` 设为 `{"allowed_tools": {"mode": "any", "tools": ["<trampolineName>"]}}`。
2. 在 `input[]` 末尾追加一条 `user_input` 步骤：
   ```text
   Required next tool call: invoke "<targetName>" using the "<trampolineName>" tool with {"name": "<targetName>", "arguments": { ... }}.
   ```
3. 响应解包时校验目标名与强制目标一致。

### 4. 延迟工具调用报错时的 Schema 提醒（Anthropic Messages）

回放 `assistant` 的 `tool_use` 时，经分发工具包装的调用按 `tool_use.id` 快照当时生效的规范化 schema。若对应的 `tool_result` 携带 `is_error: true`，在 `function_result.result` 末尾追加参考文本（超过 16 KiB 时输出精简提醒；同一条 `user` 消息内相同 `(name, schema)` 仅展开一次）：

```text
Deferred tool "<name>" schema reference: if retrying, verify arguments against this schema and invoke via "<trampolineName>" with {"name": "<name>", "arguments": { ... }}.
Schema:
<compact JSON>
```

## 四、请求与响应往返

### 1. Anthropic Messages → Interactions

- 发现轮中，`tool_reference` 在 `function_result.result` 中原位展开，`tool_addition` 在 `input[]` 原位作为 `user_input` 展开。
- 模型输出 `function_call(name: "invoke_deferred_tool", arguments: {"name": "SendMessage", "arguments": {...}})` 时，流式状态机在 `step.stop` 解包并发出 `tool_use(name: "SendMessage", input: {...})`；非流式响应直接解包。
- 后续回放历史时，非直接工具的 `tool_use` 重新包装为 `function_call(name: "invoke_deferred_tool", arguments: {"name": "SendMessage", "arguments": {...}})`，对应 `function_result.name` 同步设为 `invoke_deferred_tool`。

### 2. OpenAI Responses → Interactions

- `normalizeResponsesTools` 将 `tool_search` 降级为直接函数 `cc_tool_<hash>`，并在顶层 `tools` 末尾固定追加 `invoke_deferred_tool`。
- `tool_search_output` 转为 `function_result`，内容为命中工具的内联展开 Prompt。
- 响应侧先解包 `invoke_deferred_tool`，再还原 `custom_tool_call`（从 `{"input": "..."}` 还原）及带 `namespace` 的工具别名。

## 五、边界情况

| 场景 | 处理方式 |
| --- | --- |
| 模型省略 `arguments` 或传入 `null` / 空字符串 | 视为 `{}` |
| 模型把 `arguments` 双重编码为 JSON 字符串 | 二次解码为 JSON 对象 |
| 模型省略 `arguments` 键、把目标参数拍平在与 `name` 同级 | 收集除 `name` 外的其余键作为目标参数对象 |
| 模型通过 `invoke_deferred_tool` 调用直接工具 | 正常解包为该直接工具调用，后续历史按直接调用回放 |
| 模型递归调用 `invoke_deferred_tool` 自身（且无同名延迟工具） | 拒绝该调用 |
| 输出达到上限（`status: "incomplete"`）导致分发工具 JSON 被截断 | 丢弃未完成的未发布分发调用，按 `max_tokens` / `incomplete` 收尾 |

## 六、直接工具误包回放的缓存实测

模型偶发将顶层直接工具（如 `Read`）包进 `invoke_deferred_tool` 时，当轮出站解包为直接工具调用，下一轮历史按直接 `function_call` / `function_result` 回放。在 GitHub Copilot `/interactions`（`gemini-4-neon`）上对该回放方式做 41k token 级 A/B 实测：

- 两组使用独立随机前缀与独立 `ConversationID`，顶层工具均为 `Read` + `invoke_deferred_tool`。
- Turn 1 均由模型产出带 `signature` 的 `thought` 与 `function_call(invoke_deferred_tool, {"name": "Read", "arguments": {"file_path": "main.go"}})`。
- 对照组 A 在 Turn 2、3 原样回放 `invoke_deferred_tool`；实验组 B 保留 Turn 1 原始 `thought`（含 `signature`），将 `function_call` 与 `function_result` 改写为直接调用 `Read`。

| 轮次 | 对照组 A（原样保留 `invoke_deferred_tool`） | 实验组 B（改写为直接调用 `Read`） |
| --- | --- | --- |
| Turn 1 | HTTP 200，`Input: 40,788`，`Cached: 0`（`sig_len=608`） | HTTP 200，`Input: 41,471`，`Cached: 0`（`sig_len=544`） |
| Turn 2 | HTTP 200，`Input: 40,526`，`Cached: 38,312`（94.5%） | HTTP 200，`Input: 41,594`，`Cached: 39,414`（94.8%） |
| Turn 3 | HTTP 200，`Input: 40,615`，`Cached: 38,477`（94.7%） | HTTP 200，`Input: 41,669`，`Cached: 39,545`（94.9%） |

改写位于 Turn 1 输入前缀之后的新增尾部，Turn 2 命中率与对照组一致，Turn 3 缓存继续向前增长；保留原始 `thought.signature` 紧跟改写后的直接调用可通过服务端校验并返回 HTTP 200。
