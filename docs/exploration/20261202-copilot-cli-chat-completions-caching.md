# Copilot CLI 使用 `/chat/completions` 时的缓存命中与失效实测

实测日期：2026-12-02  
环境：GitHub Copilot CLI `1.0.118`、上游 `POST https://api.enterprise.githubcopilot.com/chat/completions`、模型 `gemini-4-neon`。

## 结论

- Copilot CLI 使用 `gemini-4-neon`（`/chat/completions`）存在与本地网关相同的长上下文空闲缓存归零问题：在 `168k` 上下文下，前缀、工具和参数完全不变，空闲 `130s` 后 `cache_read_tokens` 从 `165,908`（`98.8%`）直接降为 `0`（`0.0%`）。
- Copilot CLI 在 `/chat/completions` 上完全依赖上游隐式前缀缓存（`marks_system_prompt: false`、`marks_conversation: false`、`cache_write: 0`），不发送显式缓存标记。
- 除上游空闲驱逐外，实测还确认了三类客户端侧失效原因：跨用户轮次剥离历史 `assistant` 消息中的 `reasoning_opaque`（直接打穿其后的全部工具结果缓存）、切换 `reasoning_effort`、以及工具列表变更。

## 一、Copilot CLI `/chat/completions` 缓存机制

从 `copilot --model gemini-4-neon --log-level debug` 捕获的请求体与内部 `prompt_cache_break` 遥测事件可以确认以下行为：

1. **纯隐式前缀缓存**：请求体不含 `cache_control`、`copilot_cache_control` 或 `prompt_cache_options`，CLI 内部记录的缓存配置为：
   ```json
   {
     "arm": "control",
     "marks_system_prompt": false,
     "marks_conversation": false,
     "advisor_tool": false,
     "incremental_input": false,
     "system_prompt_layout": "legacy"
   }
   ```
   上游响应中 `cache_write` 始终为 `0`，命中计入 `usage.prompt_tokens_details.cached_tokens`。
2. **公共前缀跨会话复用**：相同工作区下的 system prompt 与 110 个工具定义（共约 `36.4k` tokens）在新建会话的首轮即可命中近期缓存。
3. **块对齐尾部损耗**：在前缀、工具、参数完全不变且命中缓存的连续轮次中，`cache_read` 稳定比上一轮 `prompt_tokens` 少 `1,958–2,761` tokens，CLI 会据此记录一条 `prompt_cache_break`（`primary_reason: "unknown"`）。
4. **会话头与 `--resume`**：CLI 发送 `X-Interaction-Id`、`X-Client-Session-Id`、`X-Initiator`（`user` / `agent`）、`Copilot-Integration-Id`、`Copilot-Harness-Id`。每次 `--resume` 会生成新的 `X-Interaction-Id`；只要上游缓存尚未被驱逐，新进程仍能正常命中（实测 `92.5%–98.8%`）。

## 二、实测数据

### 2.1 短上下文对照组（Session A，约 `38.6k` tokens）

测试方式：同一会话连续执行 6 轮 `--resume`，依次验证冷启动、连续调用、`57s` 空闲、`166s` 空闲、切换 `reasoning_effort`（`medium → high`）与移除 1 个工具（`--excluded-tools web_fetch`）。

| 轮次 | 距上轮结束 | 条件变化 | `prompt_tokens` | `cache_read` | 命中率 | API 耗时 | CLI `prompt_cache_break` 诊断 |
| --- | ---: | --- | ---: | ---: | ---: | ---: | --- |
| A1 | — | 首次冷启动（`medium`） | 38,491 | 0 | 0.0% | 18.40s | — |
| A2 | ~15s | 无（`--resume`） | 38,548 | 36,442 | 94.5% | 3.85s | `unknown`（`shortfall: 1,958`） |
| A3 | 57s | 空闲约 1 分钟 | 38,606 | 36,499 | 94.5% | 4.59s | `unknown`（`shortfall: 2,029`） |
| A4 | 166s | 空闲近 3 分钟 | 38,664 | 35,767 | 92.5% | 3.76s | `unknown`（`shortfall: 2,761`） |
| A5 | <5s | `reasoning_effort: medium → high` | 38,722 | 0 | 0.0% | 8.70s | `unknown`（`shortfall: 38,656`） |
| A6 | <5s | 移除工具 `web_fetch`（110 → 109） | 38,590 | 0 | 0.0% | 5.28s | `tools_changed`（`tools_removed: ["web_fetch"]`） |

### 2.2 长上下文对照组（Session B，约 `168k` tokens）

测试方式：首轮调用 `view` 读取一份带唯一 nonce 的 `400 KB` 文件（约 `129k` tokens），使总上下文达到 `168k` tokens，随后依次测试立即续问、`65s` 空闲与 `130s` 空闲。

| 轮次 | 请求 | `X-Initiator` | 距上轮结束 | `prompt_tokens` | `cache_read` | 命中率 | API 耗时 | CLI `prompt_cache_break` 诊断 |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | --- |
| B1 | 请求 1 | `user` | — | 38,538 | 0 | 0.0% | 12.36s | — |
| B1 | 请求 2（工具结果回传） | `agent` | <1s | 167,989 | 38,539 | 22.9% | 13.04s | 命中请求 1 全量前缀，新增 129k `tool` 内容 |
| B2 | 下一用户轮次 | `user` | <5s | 167,957 | 35,767 | 21.3% | 6.77s | `history_rewritten`（`shortfall: 132,169`） |
| B3 | 空闲 `65s` | `user` | 65s | 168,016 | 165,908 | 98.8% | 14.77s | `unknown`（`shortfall: 2,028`） |
| B4 | 空闲 `130s` | `user` | 130s | 168,077 | 0 | 0.0% | 9.06s | `unknown`（`shortfall: 167,936`） |

### 2.3 超大上下文对照（经由本地网关访问同一上游，约 `347k` tokens）

同一账号、同一 `api.enterprise.githubcopilot.com/chat/completions` 上游下，`347k` tokens 会话（前 `1 MB` 请求体逐字节一致，`X-Session-Affinity` 不变）的观测数据：

| 距上轮结束 | `prompt_tokens` | `cached_tokens` | 命中率 | 上游 TTFT | 现象 |
| ---: | ---: | ---: | ---: | ---: | --- |
| <20s（连续调用） | 345,803 | 343,343 | 99.3% | 4.93s | 正常命中 |
| 56s / 64s | 354,876 / 339,866 | 47,465 / 47,089 | 13.4% / 13.9% | 9.61s / 8.50s | 后段缓存被驱逐，仅保留前端 ~47k |
| 122s（2 分 02 秒） | 346,895 | 0 | 0.0% | 28.89s | 缓存完全失效，全量重算 prefill |
| 84s（重新预热后） | 347,522 | 344,846 | 99.2% | 5.86s | 恢复命中 |

## 三、缓存失效原因汇总

### 1. 上游隐式缓存随上下文体积与空闲时长被驱逐

隐式前缀缓存没有显式 TTL 锁定，留存时间随 KV Cache 体积增大而显著缩短：

- `~38.6k` 上下文：空闲 `166s` 后仍保持 `92.5%` 命中（A4）。
- `~168k` 上下文：空闲 `65s` 命中 `98.8%`（B3），空闲 `130s` 归零（B4）。
- `~347k` 上下文：空闲约 `1` 分钟即发生部分驱逐（仅剩前端 `~47k`），空闲 `122s` 归零。

上游驱逐时，客户端请求前缀与工具定义均无变化，Copilot CLI 的诊断日志中表现为 `primary_reason: "unknown"`。

### 2. 跨用户轮次剥离 `reasoning_opaque` 导致 `history_rewritten`

在 B1 → B2 中，两轮间隔不足 `5s`，但命中率从预期 ~99% 骤降至 `21.3%`（`132,169` tokens 失效）。对比两次请求的消息列表：

- **B1 请求 2（同轮工具续轮，`X-Initiator: agent`）**：`messages[2]`（带 `tool_calls` 的 `assistant` 消息）顶层携带 `reasoning_opaque`，总输入 `167,989` tokens。
- **B2（下一用户轮次，`X-Initiator: user`）**：Copilot CLI 移除了 `messages[2]` 上的 `reasoning_opaque` 字段，总输入变为 `167,957` tokens（减少 `32` tokens），`messages[2]` 的哈希随之变化：

```text
before: points[2] = 57f3e340ba63 (含 reasoning_opaque)
after:  points[2] = 8c997153ece5 (已移除 reasoning_opaque)
```

由于前缀在 `messages[2]` 处发生分叉，紧跟其后的 `129k` `view` 工具结果无法命中缓存，仅保留 `messages[0..1]`（system + tools + 首条 user）的 `35,767` tokens。B2 重新缓存后，B3 在 `65s` 后命中了 `165,908 / 168,016`（`98.8%`）。

检查 Session B 的 `~/.copilot/session-state/<sid>/events.jsonl` 可确认，CLI 已将每条 `assistant.message` 的 `reasoningOpaque` 完整落盘（1360 / 780 / 800 字符），剥离发生在构造下一用户轮次请求时：CLI 仅在当前用户轮次内的工具续轮保留 `reasoning_opaque`，进入新用户轮次后主动将其移除。因此正常交互式多轮对话中，只要上一轮产生过大体积工具输出，发送下一条用户消息时都会触发一次 `history_rewritten`。

### 3. 切换 `reasoning_effort`

在 A4 → A5 中，间隔 `<5s` 且 `messages` 与 `tools` 完全不变，仅将 `reasoning_effort` 从 `medium` 切换为 `high`，`cache_read` 即从 `35,767` 归零。上游将 `reasoning_effort` 纳入缓存键或改变了推理控制前缀。

### 4. 工具定义变更

在 A5 → A6 中，仅移除 1 个工具（`web_fetch`），`cache_read` 即归零，CLI 记录 `primary_reason: "tools_changed"`。工具定义位于 Gemini prompt 最前端，任何增删改都会使整条前缀缓存失效。

## 四、Copilot Chat 现状与启示

1. **长上下文空闲驱逐属于上游隐式缓存特性**：只要 `gemini-4-neon` 仅开放 `/chat/completions` 且不支持显式缓存 TTL，超过 `~1–2` 分钟空闲后的部分驱逐或归零会在官方 CLI 与本地网关上同等出现。
2. **Copilot Chat 已避免跨轮剥离 `reasoning_opaque` 导致的 `history_rewritten`**：
   - **LLM Gateway**（`internal/localproxy/chat_messages.go`、`internal/localproxy/chat_responses.go`）：响应时将 `reasoning_opaque` 编码进 `thinking.signature`（`copilotchat-chat:` 前缀）或 reasoning item，后续每轮只要客户端原样带回历史 `thinking` 块，Gateway 都会还原到 `assistant.reasoning_opaque`（上述 `347k` 会话跨用户轮次前 `1 MB` 请求体逐字节一致）。
   - **原生聊天**（`internal/desktop/chat.go:151-154`、`internal/provider/request.go:154-159`）：每条 `assistant` 消息的 `ReasoningOpaque` 随 `ProviderMessages` 持久化并原样回传，仅在切换 Provider 或模型时清空。
   - 仅当接入 Gateway 的外部客户端主动丢弃历史 `thinking` 块时，才会失去对应 `reasoning_opaque`。
3. **保持 `reasoning_effort` 与工具列表稳定**：会话中途切换思考深度或动态增删工具定义会导致整条前缀缓存归零。
