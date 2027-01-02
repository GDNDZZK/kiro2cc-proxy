# 换号截断边界持久化（Persistent Wrap Boundary）实施计划

核查基线：`/home/zzk/projects/kiro2cc-proxy`，`refusal-guard`，HEAD `5d6bcff`。路径均相对仓库根目录。本文是设计，不是已实施或已测试的变更；替代 `docs/plan-wrap-history-on-account-switch.md` 中“一次性包裹、同号恢复全部原历史”的约定。

## 1. 交付目标与数据流

**换号时折叠全部非系统历史；同号时只重建上次折叠的那一段，绝不把截断点随每轮对话向后移动。** 记住的是原始 Kiro 历史中的元素数和校验指纹，不保存 `<history>` 文本。每次从客户端重发、经 converter 转换的原体生成发送体。只有实际完整响应才能提交该次尝试使用的账号和边界。

记 `S` 为可选系统对，`Ui` 为用户消息，`Ai/Bi/Ci` 为相应账号生成的 assistant（含 converter 能回放的签名），`W(P)` 为两个元素 `[user("<history>…</history>"), assistant("OK")]`。竖线右边是 `currentMessage`，星号表示若有跨界工具结果，已按同一规则前置成文字。

| 轮次 | 转换后、包裹前 | 实际发给所选账号 | Completed 后的状态 |
|---|---|---|---|
| 1，A | `S ︱ U1` | `S ︱ U1` | `(A, None)`，首次写 |
| 2，B | `S U1 A1 ︱ U2` | `S W(U1 A1) ︱ U2*` | `(B, N1=2, H1)`，写 |
| 3，B | `S U1 A1 U2 B2 ︱ U3` | `S W(U1 A1) U2* B2 ︱ U3` | `(B, 2, H1)`，**不写**；A1 推理和签名消失，B2 签名仍在 |
| 4，C | `S U1 A1 U2 B2 U3 B3 ︱ U4` | `S W(U1 A1 U2 B2 U3 B3) ︱ U4*` | `(C, N2=6, H2)`，写；不嵌套旧包，不含 A/B 签名 |
| 5，C | 前述原历史再加 `U4 C4 ︱ U5` | `S W(U1 A1 U2 B2 U3 B3) U4* C4 ︱ U5` | `(C, 6, H2)`，不写；保留 C4 签名 |

若第 4 轮改选 A，**B → A 也是新换号**：同样全包 N2，不找回旧 A 的边界，不为 A 自己以前的签名开例外。表中 2、6 仅是这个例子的元素数，不能按客户端轮数乘二推算。

```mermaid
flowchart TD
    O[OpenAI 适配] --> V[post_messages_as / post_messages_cc]
    V --> X[convert_request: 合并历史、过滤工具、构建原始 KiroRequest]
    X --> T{拒答拦截?}
    T -->|是| L[本地响应 不选号 不记完成]
    T -->|否| P[原始前缀探针 / stream 或 nonstream]
    P --> R[call_api_with_retry: 固定开关、原始 keys、完成快照]
    D[(last-account-v2.bin)] -->|启动重放| I[CompletionRing.latest]
    I -->|只查一次| R
    R --> A[普通选号或 HammerPin: 实际 ctx.id]
    A --> B{本次目标相对快照}
    B -->|关 / 未知 / 同号无边界| N[原体或原体修复版]
    B -->|换号| F[从原体全包 switch]
    B -->|同号有边界| C{长度 指纹 结构 配对通过?}
    C -->|否| H[从原体全包 reanchor]
    C -->|是| K[只包前 N 条 carry 修正首个保留 user]
    N --> S[本次写 ARN 再 Generate 或翻译 Create 发送]
    F --> S
    H --> S
    K --> S
    S -->|可重试失败 同一快照| A
    S -->|400 签名拒绝且可修| Y[仅推进对应原体或 carry 体的修复]
    Y --> A
    S -->|2xx| U[ApiResponse.route 携带本次有效边界]
    U --> E{ResponseOutcome.report}
    E -->|其他或未回报| Z[不改完成记录]
    E -->|Completed| J[UpstreamFeedback.completed → Affinity.on_completed]
    J -->|状态变化才 place| I
    I -->|变化后串行异步写一槽| D
```

**现状定位。** `src/kiro/provider/retry.rs:398–446,613–623` 目前只快照账号，`switched_from` 在同号返回 `None`，所以直接用原体；`history_wrap.rs:45–114` 只有 `history[keep..]` 全包与 `truncate(keep)`；`src/kiro/affinity.rs:182–185,519–538` 查、比的都只有账号。三处必须联动，仅改判断会变成“每轮全包”，仍会丢掉 B2 的签名。

保持默认关闭、原选号与软硬限额、重试与退避、会话 ID、拒答拦截、签名拒绝缓存接口和用量口径。`src/openai/handlers.rs:272` 复用 `post_messages_as`；`/v1`、`/cc`、流式、非流式以及实际进入对话 provider 的 `/compact` 共用这套逻辑。`call_mcp_with_retry` 不涉及会话，不改。

## 2. 边界坐标、指纹与不可信历史

### 2.1 仅用原始 Kiro 元素坐标

`h = request.conversation_state.history`，指 `src/anthropic/converter/convert.rs:156–266` 完成合并、工具清理后，**本次还没做包裹、签名修复、ARN 重写、Create 翻译**的那份体。`keep = system_pair_len(&h)`，`L = h.len() - keep`。切点 `cut = keep + N`（半开区间），`P = h[keep..cut]`，`T = h[cut..]`。`wrap_count = N` 是非系统 `Message` 数，不含 current、不含系统对、不含新加的两个合成元素，也不是最后下标、工具块数或 `input` 项数。用 `try_from`、`checked_add` 和 `get` 做受检转换与切片；切勿按记录大小分配内存、越界或 `min(N,L)` 猜切点。

- 复用 `history_wrap.rs:120–138` 的 0/2 识别：首 user 无图无工具上下文，次 assistant 恰为 `HistoryAssistantMessage::SYSTEM_ACK`，且没有 `message_id`、`tool_uses`、`reasoning_content`。`history.rs:98–172` 有 system、单独 thinking 前缀或 GPT 引导语都可能产生该对；普通 `OK` 不是系统确认。每次重新识别，不持久化 `keep`。系统对不进指纹；只有它变化时仍按当前 `keep` 切非系统段，不因此暴露旧签名，但缓存可能变化。
- 仅以 `conversation_key` 校验通过的最终 `conversationId`（RFC4122 UUID v4 形态）查表，账号取 `ctx.id`，0 是有效 ID。`Binding`、`Placement`、前缀族、账号池、上次失败尝试都不是完成记录。`session.rs:196–248` 两条派生路径都含租户、首条角色及截断文本；即使有 `metadata.user_id`，改写首条也可能换 ID。无显式标识时还受 system 与排序工具名影响。

### 2.2 持久化 `(wrap_count, prefix_hash)`，不是只存长度

只看长度挡不住等长编辑、删早期消息后补新消息、同一会话从旧分支续写。采用已有 `sha2::Sha256` 的前 8 字节作为 `u64`，与 `N` 一起比较。定义可重复的输入口径：

1. 仅在独立解析出来的工作副本中，先去掉**候选 P 内** assistant 的 `reasoning_content`，不碰 T。它本来绝不参与渲染；拒绝缓存、推理回放有无变化，不应让已隐藏的 A 签名扰动切点。验不过也只会全包，无需恢复 P 的推理。不得改 `request_body: &str` 或未包裹路径。不要仅哈希最终文本：文本省略了图片内容和调用 ID，容易把不同历史误当相同。
2. 依次喂入固定域 `b"kiro-wrap-prefix:v2\0"`、`wrap_count.to_le_bytes()`（固定 `u32`）、上述类型化 `&[Message]` 的紧凑 JSON 数组（用 `serde_json::to_writer(&mut hasher, &prefix)` 流式写入 `Sha256`，不要给整段含图历史再建一份长字符串）。对象按仓库当前类型字段和 `serde_json::Value` 的稳定键序，数组保序；包含消息变体、正文、工具 ID/名称/参数、结果状态与内容、图片、消息 ID 以及历史 user 自带字段。两条路径共用一个函数，固定样例锁定序列化；不依赖随机 `HashMap` 顺序、`DefaultHasher` 或平台字宽。取 `digest[..8]` 转为 `[u8; 8]` 后 `u64::from_le_bytes`，非零 N 下哈希值 0 也合法。顶层配置、当前消息、边界后的首 user、尾轮、ARN、账号、时间和系统对均不参与。
3. 指纹用来发现意外编辑，不是来源证明、鉴权码或缓存键。序列化口径或历史模型字段变化可能多触发一次全包；不能把摘要、图、参数、签名、推理明文写日志。文件仅存 §6 的定长字段，不保存内容。哈希或序列化本身失败与“不匹配”不同，必须脱敏中止。

### 2.3 决策表（逐尝试决定，逐完成提交）

| 请求快照 / 实际目标 | 本次有效体 | 成功回传的 `wrap_boundary` |
|---|---|---|
| 关闭；或无可用上次记录；或同号且无边界 | 原路径，仍允许原签名修复 | `None`；有有效会话键仍记录完成账号 |
| 已知 A，选 B ≠ A | `switch`：全包当前 `L`，不尝试旧 N | `Some(L, hash(全部非系统历史))` |
| 同号有边界，`0 < N < L`，前缀、切点、配对通过 | `carry`：只包 P，保留 T | 原 `Some(N,H)`，**不写 L** |
| 同号 `N == L > 0` 且指纹相同（例如重放换号那次输入） | `carry` 但没有结构化尾巴，等价全包；结果在 current 处理 | 原 `Some(N,H)`，无可修尾签名 |
| 同键 `L < N`、等长或更长但指纹不同、角色错位或工具配对不安全 | `reanchor`：**按本次原体全包 L**，不透传、不截到旧 N、不借旧包拼接 | 新 `Some(L,Hnew)`；只有 Completed 后替换，失败保留旧值 |
| 上述应包分支但 `L == 0` | 不造空标签；无结构化结果才返回 `Ok(None)`，否则固定错误 | `None`，本次实际没有包；有旧边界且完成则清除此键的边界 |
| 开启时整包 JSON 解析失败；或进入包裹后无法反序列化、空模型/空会话、计数无法编码、重建后会话改变 | `Err(anyhow!(WRAP_ERROR_MSG))`，不发原体、不重试换号掩盖错误 | 无提交 |

失配时恢复原体会直接重放无法归属的签名；按旧 N 强切也可能把旧签名留在 T。因此宁可让失配这一轮失去部分本号推理、历史图片与缓存，也要全包。**同账号、同 N、不同 H 仍是状态变化**，必须能持久化，否则下一轮会再次全包并吃掉刚产生的新签名。相反，尾巴自然增长不是状态变化。开关 PUT 本身不扫表、不删文件；关闭期间按原体发送，实际无包的完成记录按上表变为无边界，重新打开不能追溯补出已丢的边界。开关切换不影响已经开始的重试或在途反馈。

**保证范围。** 对同一有效键、记录仍在、功能持续开启、按序追加的客户端历史，切点以前的结构化签名和推理不会再发给新账号，切点以后的有效签名保留。下列情形不能承诺“永远”：

- 改写首条导致新键、v2 首次启用、容量淘汰、读盘失败等都是未知，按既有首次语义不包。`try_extract_route_keys_from_request` 的 `Ok(None)` 不等于解析 `Err(())`。不跨会话搜相似前缀来猜来源。
- 指纹只覆盖 P。共享 P 但替换 T、把旧签名手工塞到 T 或普通正文、回退到更短历史完成后又恢复旧分支，不能由一个最新切点识别出所有签名归属。空历史完成也不再有可验证锚点。并发请求各持自己的快照，按完成回调入锁次序生效，不保证分支因果；不持锁跨上游 IO，不合并两个切点或取 `max(N)`。若要对任意分支证明归属，需要另做逐回复来源跟踪，不在本计划内。

## 3. 纯转换、首个保留 user 与双 API

### 3.1 代码核查：为什么不能只保留尾巴

- `convert.rs:53–118,134–139` 先把内联 system 归并或跳过工具变更事件，丢弃末尾 assistant prefill，单独取最后一个 user 作为 current。`history.rs:174–238` 只处理剩余消息，连续 user 合为一条，连续 assistant 也合为一条；尾部孤立 user 自动配 `OK`。不能假设每条客户端消息占一个元素，甚至可能以 assistant 开始。`merge_assistant_messages` 保留最后一个可回放的 reasoning；不能恢复 converter 已过滤或合并掉的签名。
- `history.rs:325–368` 的 `merge_user_messages` 用 `process_message_content_with_tool_filter(..., all_images.len(), |_| true)`，按消息顺序汇集结果和图片，非空文本 LF 连接，无正文用 `(tool result above)`。所以常规 `U2 B2 U3` 时 `h[cut]` 确实是历史 U2，结果仍为结构化；**可以同口径文本化，但不能直接传给原函数**。连续 user 若都在保留侧，会成为一个带全部图片和结果的 user，应整体处理，不能假装拆出原 U2。若第 2 轮输入末尾已是连续 user，例如 `… A1 Ux U2`，当时 `Ux OK` 在 P，下一轮 `… A1 Ux U2 B2 U3` 会变成 `merge(Ux,U2) B2`，旧 `OK` 消失；校验失败必须全包，不能按旧下标误切 B2。
- `conversation.rs:78–167,233–296` 中 current 的内层是 `UserInputMessage`，历史 `HistoryUserMessage.user_input_message` 是 `UserMessage`；两者均有 `content: String`、`user_input_message_context: UserInputMessageContext`、`images`、`origin`、`model_id`。current 的 context 始终序列化，含本次 `tools`；历史 context 两个数组都空时整个省略。不要把 current 强转成历史类型，不要复制当时的工具定义到历史。
- `convert.rs:185–233` 和 `converter/tools.rs:20–101` 的校验用全历史 ID 集合过滤**当前**孤立/重复结果，必要时重建图号，再删无结果的历史调用并补工具定义。它既不保证每个历史结果都合法，也不保证结果就在紧邻 user。晚到的结果还可能使上轮被删的调用在本轮重新出现。不能假设仅修 `h[cut]` 就对所有输入足够。

### 3.2 拟修改 `src/kiro/provider/history_wrap.rs`

在 `WrappedRequest`、`WrapStats` 和 `wrap_history` 原位置扩展；下面均为拟定内部接口，`WrapBoundary` 见 §4。保留 `WRAP_ERROR_MSG`、`system_pair_len`、`render_history`、`render_result` 及原转义/占位逻辑。更新模块首注释和所有旧测试的全包调用。

```rust
// 请求意图与实际模式分开：请求 carry 可能实际全包
pub(super) enum WrapIntent { Switch, Carry(WrapBoundary) }
pub(super) enum WrapMode { Switch, Carry, Reanchor(Mismatch) }
pub(super) enum Mismatch { Short, Prefix, Shape, Pairing }
// 以上派生 Clone, Copy, Debug, PartialEq, Eq
// WrappedRequest 追加 pub(super) boundary: WrapBoundary, mode: WrapMode
// WrapStats 追加 pub(super) retained: usize, boundary_results: usize
pub(super) fn wrap_history(body: &str, intent: WrapIntent)
    -> anyhow::Result<Option<WrappedRequest>>;
fn boundary_for(prefix: &mut [Message]) -> anyhow::Result<WrapBoundary>;
fn validate_tail(prefix: &[Message], tail: &[Message], current: &UserInputMessage)
    -> Result<(), Mismatch>;
// 替换原 prepend_current_results；调用点分别传 current 或历史 user 的两个可变字段
fn prepend_results(content: &mut String, context: &mut UserInputMessageContext,
    names: &HashMap<String, String>) -> usize;
```

1. `wrap_history` 仍解析 `KiroRequest`，先校验原 conversation 和 model、处理空历史。`Switch` 直接 `boundary_for` 全段；`Carry` 先比长度，再用 `boundary_for` 校验 P，再 `validate_tail`。`boundary_for` 限非空，按 §2.2 清掉工作副本该段的推理并返回计数和指纹。失配则选完整非系统段重新计算；在此决定以前**不得**改任何正文、移动结果、替换元素。`N == L` 不读 `h[cut]`，直接复用全包转换逻辑。
2. **部分包的配对检查**：P 非空且末项是 assistant；非空 T 从 user 起、按 user/assistant 交替并以 assistant 结束，不能仅检查 N 奇偶。先以只读遍历收集 P 的调用 ID 和已被 P 内结果消费的 ID，保留待回填集合。首个保留 user 的每个结果须恰好消费一个待回填 ID，允许并行反序，消费后无遗留。再逐轮检查 T 的每组 assistant 调用与其后 user（最后一组用 current）结果的 ID 一一对应；无调用时不应有结果。用局部 `HashSet<&str>`，不依赖结果顺序，拒绝空 ID、重复调用/结果、先结果后调用、跨侧重用同一 ID 等歧义。P 中已闭合的调用只用于文本，不强求相邻，但不能重用已消费 ID。若晚到的 P 结果落在更后面的 user/current，或混有 P 与 T 的结果，或不能证明结构化尾段闭合，返回 `Pairing` 走全包，不丢结果、不孤立输出。该检查刻意比 converter 严格，代价是非常规工具序列本轮会丢失结构化回放。全包无结构化历史配对要保留，不因这些歧义再循环降级。
3. 对最终 P **只调用一次** `render_history(P, &mut names)`，复用现有角色、转义、工具参数、`unknown`、错误提示和图片省略规则；不序列化旧推理、签名、消息 ID 到文本。`names` 只来自 P，不能用 T 的同名调用覆盖。先 `let mut tail = history.split_off(cut)`，再 `history.truncate(keep)`，追加 `Message::user(wrapped_text, model_id)`、`Message::assistant("OK")`。完成下一项的结果处理后才 `history.extend(tail)`；不要丢掉 T 或把 U2 放进 `<history>`。
4. `prepend_results` 复用 `history_wrap.rs:257–281` 的 `mem::take(&mut context.tool_results)`，按原序通过 `render_result(..., names)` 用 LF 连接；原正文为空白或精确占位则替换，否则追加 `\n\n` 和原正文。无结果返回 0 且不改字节。**T 非空只对 T[0] 的 user 做一次**，计入 `boundary_results`；**T 为空只处理 current**，计入 `current_results`。两处都用 `omit_attached_images=false`，保留该条的图、编号、工具、模型、来源与真实正文。不能调用历史图省略分支处理保留的 U2；不能把正常回应 B2 调用的 U3 结果也文本化。不要重新跑 converter 的过滤器。
5. `messages=N`、`retained=L-N`；`chars`、`omitted_images` 仅统计 `<history>` 文本及其中省略的图。序列化后重新 `KiroProvider::extract_route_keys_from_request`，核对 conversation 不变。保留顶层字段与工具定义（包括占位定义）。失败沿用固定错误，不透传、不打印原文。计算与配对遍历在完成索引锁外；正常 carry 每请求解析、校验和渲染一次，随历史大小线性增长，不持久化请求体。

### 3.3 协议合法性与缓存验收口径

以 A1 调用 `a:Read`、U2 返回 `a` 和一张图、B2 带签名且调用 `b:Write`、U3 返回 `b` 为例：

| 路径 | 第 3 轮必须观察到的结构 |
|---|---|
| GenerateAssistantResponse | `KiroRequest` 可反序列化；历史为 `S, W.user, OK, U2*, B2`。U2* 开头是同第 2 轮的 `[Tool Result: Read]`，有原图而无结构化结果 `a`。B2 保留 `messageId`、`reasoningContent.reasoningText.{text,signature}`、`toolUses[b]`；current U3 保留 `toolResults[b]` 和 `tools`。无 A1 推理或签名。 |
| CreateResponse | `src/kiro/create_response/request.rs:41–175` 先遍历 history 再处理 current。`input` 是系统对（如有）、文本 user、OK、U2* 的 `input_text/input_image`，接 B2 的 `type:reasoning`（`encrypted_content` 是其 reasoning 的 JSON 字符串）、非空 assistant 正文、`function_call(b)`、`function_call_output(b)`、U3 正文/图。不存在 `function_call(a)` 或孤立的 `function_call_output(a)`。顶层 `reasoning` 是生成配置，不是历史签名；`tools` 仍来自 current。 |

因此在仓库的请求类型、历史展开和工具配对契约内可以合法表示部分包裹，不需改协议模型或翻译器。真实上游对内容、签名和缓存的接受程度不能由单测证明。

**逐字节验收的对象：** 稳定样例（相同系统对、模型、工具、用户输入及图片，无额外动态注入，结果未被过滤）下，Generate 比较第 2 轮的整段 `history` 与第 3 轮 `history[..keep+2]` 的序列化字节，再比较 U2 的共同字段 `content/modelId/origin/images` 及无结果语义。Create 两条路径都用 `push_user_items`，比较第 2 轮整个 `input` 与第 3 轮等长条目前缀的序列化字节，另核对模型与工具。**不是比较两次 HTTP body 的开头**：Generate 的 `currentMessage` 和 `history` 是不同字段，context 可为 `{}` 或省略，工具定义随 current 移动；Create 数组还会继续增长。

`convert.rs:135–138,171–205` 只对当轮追加知识提示、输出格式指令、动态 `<system-reminder>`，还可能筛结果并重排图片；历史 user 不会自动重放这些附加内容。连续 user 合并、系统基线、占位工具或模型变化也会产生差异。不能把当轮提醒复制到历史来伪造命中。前缀稳定只是提高复用机会，受上游账号、TTL 等影响；`core.rs:314–329` 的 `prefix_family` 只看模型、工具和 `history[0]`，不是实际命中证明。`post_messages.rs`、`post_messages_cc/mod.rs` 的 `PrefixProbe` 以及 converter 的回放统计仍基于包裹前输入，可能高估；`dump_kiro_request_body` 也不是最终发送凭证。不改 `src/cache/` 或新增敏感 dump。

## 4. 请求快照、发送缓存及完成反馈

### 4.1 `src/kiro/affinity.rs`：完整状态一次读、一次比

在 `Completion` 旁增加下列可复制内部值。继续用 `Completion` 作为磁盘/内存槽，保留 `key, account, ts_ms` 并增加 `boundary: Option<WrapBoundary>`。不要用两个查询分开取账号和边界。

```rust
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct WrapBoundary { pub(crate) wrap_count: u32, pub(crate) prefix_hash: u64 }
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct CompletedState { pub(crate) account: u64, pub(crate) boundary: Option<WrapBoundary> }
// CompletionRing
fn get(&self, key: u128) -> Option<CompletedState>;
// CompletionStore
fn record(self: &Arc<Self>, key: u128, account: u64, boundary: Option<WrapBoundary>);
fn record_at(self: &Arc<Self>, key: u128, account: u64, boundary: Option<WrapBoundary>, now_ms: u64);
// Affinity
pub(crate) fn last_completed(&self, conversation: &str) -> Option<CompletedState>;
pub(crate) fn on_completed(&self, keys: &RouteKeys, account: u64, boundary: Option<WrapBoundary>);
fn on_completed_at(&self, keys: &RouteKeys, account: u64, boundary: Option<WrapBoundary>, now: Instant);
```

- `last_completed` 替换生产 `last_completed_account`：按 `conversation_key` 取 `latest` 指向的完整槽并复制状态，不续期。旧 `last_completed_account(&self, conversation: &str) -> Option<u64>` 可限 `#[cfg(test)] pub(crate)`，只投影 `last_completed(...).map(|s| s.account)`，减少现有 affinity、Admin 测试改动。原 `on_completed[_at]` 和 `record_at` 测试调用传 `None` 或指定边界；生产调用点在 `api.rs:67`。
- `record_at` 在原 `ring.lock()` 临界区内比较 **当前** `ring.get(key) == Some(CompletedState { account, boundary })`，相等立即返回，早于 `next_timestamp`、`place`、分配 oneshot 和 `persist_slot`。这只是从 record 返回，不能跳过 `on_completed_at` 的 `complete_conversation` 与前缀族刷新；记录仍放在 `prefix_family=None` 早退之前。比较不含时间戳、attempt、mode、尾长、端点或模型。首次、换号、重锚改变边界或清除旧边界才写一条；同号正常 carry 无论尾巴多长、是否修了 B 的签名，都不刷新磁盘或淘汰年龄。

### 4.2 `src/kiro/provider/retry.rs`：原体、全包与部分包不能串用

保留 `pub(crate) async fn call_api_with_retry(&self, request_body: &str, is_stream: bool, is_compact: bool, bound_ids: &[u64]) -> anyhow::Result<super::ApiResponse>`。在原 `switched_from` 处用 `fn wrap_intent(previous: Option<CompletedState>, credential_id: u64) -> Option<WrapIntent>` 替代只返回旧 ID 的函数：`let prev = previous?;`，不同返回 `Some(WrapIntent::Switch)`，相同则 `prev.boundary.map(WrapIntent::Carry)`。日志旧 ID 来自快照，不再用 `from.is_some()` 同时控制包裹和日志。

1. 入口保留开关快照；`try_extract_route_keys_from_request` 仍区分解析失败和合法缺键。在原 `previous_completed_account` 处仅开启时查一次 `last_completed`。循环外把单 `wrap_cache` 换成 `switch_cache`、`carry_cache` 两个 `Option<Option<WrappedRequest>>`，区分未算、无可包、已算。固定快照只有一个候选 N；不需要按账号建表。`reanchor` 属于 carry 请求的实际结果，不把部分体缓存当成换号体。
2. 普通选号和 `HammerPin` 汇合得到 `cred_id`，端点确定后、`:613–623` 的 `rewrite_profile_arn` **之前**，逐次由 `wrap_intent(previous, cred_id)` 选缓存槽。需要生成时一律 `wrap_history(request_body, intent)?`，不从旧包、修复体、含 ARN 体或 Create JSON 再生成。拿到本次 `wrapped: Option<&WrappedRequest>` 后依 §5 选实际基体。每次重写当前凭据 ARN，再原样走 `GenerateAssistantResponse` 或 `to_create_response_request` 和本次请求头。缓存至多两份未写 ARN 的派生体；不为了失败重试重复解析。路由偏好、`on_routed`、限额始终看原 keys，不用变换体反过来影响选号。
3. 在 `:783–792` 每次构造 `UpstreamRoute` 时，`route_keys` 仍取 `w.route_keys.clone()` 或原 keys，新增 `wrap_boundary: wrapped.map(|w| w.boundary)`。从**本次实际选中**的体取，不能从上次 cache、意图、重试次数或当前 `history.len()` 反算。修复只删尾段 reasoning，不改有效边界和包裹后的 `history[0]`。拿到 2xx 仍仅 `report_success` 并返回已有 `ApiResponse { …, route }`。

### 4.3 `src/kiro/provider/api.rs`：只加一个内部字段

在 `UpstreamRoute.route_keys` 旁加 `pub(super) wrap_boundary: Option<crate::kiro::affinity::WrapBoundary>`。**只传 `Option<u32>` 不够**，完成时没有原体可算指纹；带两个标量的一个字段足够。`UpstreamFeedback::completed(&self) -> ()` 保持先 `report_response_completed`，有 keys 再 `affinity.on_completed(keys, self.route.credential_id, self.route.wrap_boundary)`。不重新读取开关，不向 handler 传体。`src/kiro/provider/tests.rs:688` 的 `throttled_route(credential_id: u64, endpoint: EndpointName) -> UpstreamRoute` 字面量补 `wrap_boundary: None`。

无需增加 `ApiResponse` 字段、修改 handler 解构或接口：`handlers/stream.rs:78–121` 将 route 交给 `UpstreamFeedback::new`，`stream/context/mod.rs::finish_at_eof` 调 `outcome.report`；`handlers/nonstream.rs:206–220,349,530` 同样。`src/anthropic/stream/outcome.rs:141–152` 只有 `ResponseOutcome::Completed` 调 `completed()`，含现有有收尾理由的纯 thinking。拒答、空响应、异常、截断、未读完且没回报的流、仅 200 头、本地拦截均不提交。此处不重新定义上游结局。

| 重试前快照 | 同一 provider 请求内的实际尝试 | 唯一允许提交的状态 |
|---|---|---|
| `(A,None)` | B 全包失败 → C 全包成功 | C 完整完成才记 `(C,L,H)`；B 从未接管 |
| `(A,None)` | B 全包失败 → A 成功 | A 原体或 A 已修复体，`(A,None)` 不变，不写 |
| `(A,N,H)` | B 全包失败 → A 成功 | A 回到自己的 carry 或其修复版，不是裸原体；正常不写 |
| `(B,N1,H1)` | B 部分包 → C 全包失败 → B 部分包成功 | B 回到 N1；若 C 完成才换成 `(C,L,H2)` |
| 任意 | 所有尝试失败，或最终 2xx 后拒答/截断 | 不写；下个请求仍以上次 Completed 为准，不在已消费响应后补一次选号 |

## 5. 400 签名修复与日志

### 5.1 修复绑定到实际发送的历史坐标系

`src/kiro/provider/errors.rs:194–255` 从顶层 `message` 或 `/error/message` 解析 `messages.K`，用 `strip_history_reasoning_at` 操作 Kiro `history[K]`。例：`keep=2,N=6`，原 T 首 user 在 8、其 assistant 在 9；包后分别在 4、5。上游点名 `messages.5`，直接删原 `history[5]` 会误删 P 内另一签名。`N=2` 时错用原下标恰巧不显错，不能只测两条。Create 一条 assistant 可展开多个 `input` 项，**不将 `K` 当作 `input[K]`，也不做偏移加减回写原体**。

继续一律 `wrapped.is_none()` 才修复的好处是简单，但 B 尾签名被拒后每次 carry 都会原样 400。推荐只对部分包启用现有修复算法，**原体、部分包各自的基体与进度隔离，全包永不修复**。不改 `errors.rs`、`SignatureRepair`、拒绝缓存或 `MAX_TARGETED_SIGNATURE_STRIPS=4`。

在 `retry.rs:24–89,445–448,619–623,816–820,895–915` 按以下表替换判断。循环外明确 `raw_repair`、`carry_repair` 两个 `SignatureRepairState::default()`；只各持有自己删改后的 `body`，不复制初始字符串。状态机 `advance(&mut self, original_body: &str, error_body: &str) -> bool` 的第一个参数语义为**该状态的未修复基体**，可改名 `base_body`。`finish(self) -> SignatureRepair` 确认最后一项，`finish_wrapped(self) -> SignatureRepair` 只返回 `outcome`，保留既有已确认项和真实的 `stripped_all`。

| 有效形态 | 本次 ARN 之前的发送体 | 400 签名拒绝（先保留 profileArn 缺失分支） | 最终 2xx 返回给 handler 的修复结果 |
|---|---|---|---|
| 原体 | `raw_repair.body.as_deref().unwrap_or(request_body)` | `raw_repair.advance(request_body, &body)` | `raw_repair.finish()` |
| `Carry` 且 `w.stats.retained > 0` | `carry_repair.body.as_deref().unwrap_or(&w.body)` | `carry_repair.advance(&w.body, &body)`，后续删改累积在该状态的 body | `carry_repair.finish()`，只有同一部分包的成功能确认其待定项 |
| 全包 `Switch`、`Reanchor`、无尾 `Carry` | `w.body`，即使另一状态有 `body` 也不能覆盖它 | 不调用 `advance`，仍拒绝则走 `UpstreamRejected` | 对本请求可能推进过的那一个状态调用 `finish_wrapped()`；绝不确认待定项 |

**为何无需合并两份结果：** 固定快照下，有旧边界时原账号只能走 carry/重锚（空历史例外），其他账号只能全包；反之仅原体路径能推进修复。因此最终全包时用 `previous.and_then(|s| s.boundary).is_some()` 选择 `carry_repair.finish_wrapped()`，否则 `raw_repair.finish_wrapped()`。无历史不可能推进签名修复。示例：B 部分包删 `sB` → 重试被限流 → C 全包成功，不能把 `sB` 写成坏签名；若 C 失败再回 B，则复用 B 修复版，B 的成功才可确认。

- 部分包中系统对和合成对无 reasoning，只有 T 的 assistant 可被 `strip_history_reasoning_at` 命中。沿用已有映射与预算保护：同一位置再次被点名不确认误删项；索引缺失、非签名位置、映射不符或逐项预算耗尽时，只在**当前部分体**尝试 `strip_history_reasoning`，即最多剥剩余 T 的推理。不要拿 Create 数组下标猜删其他体。现有 `advance` 遇 `None` 也可能确认上一项；在 `call_api_with_retry` 的部分包签名错误分支，若 `Self::rejected_history_index(&body).is_none()`，先清掉该状态的 `unconfirmed` 再调用 `advance`。这是保守处理无法定位的拒绝，原体分支行为保持不变。无可删或已全剥则原错误退出。
- 仅 `is_thinking_signature_invalid` 且推进成功才沿用原 `attempt_limit += 1; continue`，无新增按账号重置预算、退避或凭据惩罚。即使是强灌也必须在无可修时退出。主动包裹本身不是坏签名，不设置 `stripped_all`、不生成 `rejected`；`handlers/{stream,nonstream}.rs` 在拿到响应后就会 `remember_rejected_signatures`，与边界等待 Completed 是两条不同时间线。

### 5.2 发送日志

在 `retry.rs:719–755` 两个 permit 均已获得、实际 `.send()` 前记录 `[HISTORY-WRAP]`。换号 `mode=switch` 用 info；同号 `mode=carry` 用 debug；失配 `mode=reanchor` 用 info 加枚举原因 `short|prefix|shape|pairing`，不能误记成换号。把 `last_wrap_target` 改为上一次实际发送的 `(cred_id, mode)`，相同连续重试不刷屏，发送未包体才清空。无包或排队失败不打包裹日志。保留已有 `from_credential_id/to_credential_id/attempt/api/messages/chars/omitted_images/current_results`，增加 `retained/boundary_results`；carry 的 from 和 to 相同。它表示尝试而非完成。不记录会话键、指纹、正文、签名、原始错误体、工具数据、图片、ARN 或密钥；修复日志只需模式、是否全剥等标量，不新增 dump 或指标。

## 6. v2 二进制持久化与 Admin

### 6.1 用新文件名区分，绝不按长度探测版本

旧 `last-account.bin` 无文件头，32 B/槽。只加 `u32` 是 36 B，另加 `u64` 指纹紧排是 44 B；推荐 **48 B = 32 + 4 + 8 + 4**，末 4 B 用现成 CRC32 检测意外等长损坏，不靠 Rust 对齐补位。40 B 不能直接容纳两字段。`lcm(32,40)=160`，5 条旧记录也像 4 条 40 B 新记录；**48 B 也有 `lcm(32,48)=96` 的歧义**，而 `load` 还会截去残尾。不能先按新宽度打开旧文件试解，也不能依赖 UUID、CRC 或空文件猜年代。

采用配置同目录 **`last-account-v2.bin`**，临时文件 **`last-account-v2.bin.tmp`**。版本在文件名，v2 仍从 0 B 开始，无头、无预分配。固定魔数/版本头也可区分格式，但要改所有偏移、尾截断和整理逻辑，旧程序回滚还可能把头当旧槽；原地重置会破坏回滚。旧记录只有账号，不可能还原 N/H。按提供的 hp 场景（旧文件刚创建、空或少量记录）不值得迁移。

- `src/kiro/affinity.rs` 在 `SLOT_BYTES` 旁新增 `pub(crate) const COMPLETION_FILE: &str = "last-account-v2.bin";`。`src/main.rs::main()` 原 `:257–263` 用 `throttle_data_dir.join(COMPLETION_FILE)`，`Affinity::init_completion_ring(&self, path: PathBuf, capacity: usize) -> ()` 仍异步在提供服务前调用一次。其已有 `spawn_blocking` 中仅对生产 v2 路径用 `symlink_metadata(path.with_file_name("last-account.bin"))` 检查旧名，存在则每次启动汇总一次 info/warn「旧版完成记录已忽略，未迁移」；NotFound 静默，其他检查错误脱敏告警，不阻塞 v2。**不读、不截、不改权限、不跟随、不删除旧文件**。两者都在时只重放 v2；v2 损坏也不回退旧文件。
- hp 上旧路径 `/data/kiro2cc-proxy-zzk/data/last-account.bin` 保留；新路径同目录 `last-account-v2.bin`。首次无 v2 是冷启动，活跃旧会话的首次请求也可能发送原历史；需要连续隔离时应在旧会话结束后切换，不能把旧文件改名冒充新文件。保留 `.gitignore` 的旧两项，在 `# Runtime files` 下追加新两项。单进程写、持久卷、可写目录及同目录临时空间要求不变。

### 6.2 槽协议、重放与缩容

`src/kiro/affinity.rs::Completion::{encode(self) -> [u8; SLOT_BYTES], decode(bytes: &[u8; SLOT_BYTES]) -> Option<Self>}` 逐字段小端编解码，不序列化 Rust 内存布局。`SLOT_BYTES: usize = 48`，槽 i 偏移 `i × 48`，容量默认 10,000，满时 480,000 B（480 KB，468.75 KiB）。

| 字节偏移 | 类型 | 说明 |
|---|---|---|
| `0..16` | `u128` | 原 UUID v4 会话键 |
| `16..24` | `u64` | 完成凭据 ID，允许 0 |
| `24..32` | `u64` | 原 `ts_ms`，仍校验 `1..=MAX_VALID_TS_MS` |
| `32..36` | `u32` | `wrap_count`，0 表示无边界，`Some` 必须 >0 |
| `36..44` | `u64` | `prefix_hash`，无边界必须为 0，非零 N 不用 0 作哈希哨兵 |
| `44..48` | `u32` | `crate::kiro::parser::crc::crc32(&buf[..44])`，现有 ISO-HDLC，先算后写 |

非法 UUID、时间、`N=0,H!=0`、全零或 CRC 不符按损坏整槽处理，不能把坏边界静默降成有效账号加 `None`。CRC 不是版本识别、认证或原子写保证。`CompletionRing::load` 残尾 1–47 B 才截，整槽损坏原位留空，`rebuild` 仍按 `(ts_ms, 槽号)` 重放**整条状态**，不能从不同槽拼账号和边界。重启只恢复完成索引，不恢复路由绑定。沿用 `next_timestamp` 的进程内递增和既有跨重启回拨限制：时钟倒退时重放可能选中旧记录，不能宣称严格断电一致。

`checked_slot_offset`、`write_slot`、`stage_ring`、`CompletionRing::{place,retained_from_slots}`、`CompletionStore::{persist_slot,resize,resize_with_disk_guard}` 已按 `SLOT_BYTES` 或完整 `Completion` 操作，不另写存储算法。保持物理槽计数、未满追加、满后最小戳堆覆盖、只删除仍指向被覆盖槽的 latest、oneshot 链顺序、epoch 过滤旧写、revision 冲突重试一次。扩容不整理；缩容保留最新 N 条物理记录，锁外排序和写临时文件，校验后 rename 成功才切换句柄与内存。保留拒绝链接/非普通文件、Unix 0600、写失败暂停磁盘但内存继续、异步不强制 fsync 的语义。坏槽可能使同键旧值重新成为最新，崩溃或积压也可能丢记录；不把此功能描述为永久安全存储。更新 `open_ring`、`load`、`persist_slot`、`resize_with_disk_guard`、`init_completion_ring` 中指向旧文件的诊断和注释（旧名检测除外）。

**存储改动锚点（除 §4.1 所列接口外均不改签名）：** `src/main.rs::async fn main() -> ()` 只改启动实参；`Affinity::async fn init_completion_ring(&self, path: PathBuf, capacity: usize) -> ()` 只加旧名提示和改诊断，初始化失败保留内存降级。以下仅替换诊断中的旧文件名，不变更输入、锁和错误处理：

```rust
fn open_ring(path: &Path) -> std::io::Result<std::fs::File>;
// CompletionRing
fn load(file: &mut std::fs::File, capacity: usize) -> std::io::Result<Self>;
// CompletionStore
fn persist_slot(self: &Arc<Self>, op: SlotWrite, entry: Completion, capacity: usize, epoch: u64,
    previous: Option<tokio::sync::oneshot::Receiver<()>>, done: tokio::sync::oneshot::Sender<()>);
fn resize_with_disk_guard(&self, disk_guard: tokio::sync::OwnedMutexGuard<Option<std::fs::File>>,
    path: &Path, capacity: usize) -> std::io::Result<()>;
```

### 6.3 管理与说明文件

- `src/admin/handlers.rs::set_wrap_history` 的两处 `join("last-account.bin")`（`:571,578`）均改用 `COMPLETION_FILE`，同步 `:563,585` 文案。否则缩容可能 rename 到旧路径并切错句柄。签名不变：`async fn set_wrap_history(State(state): State<AdminState>, payload: Result<Json<super::types::SetWrapHistoryRequest>, axum::extract::rejection::JsonRejection>) -> impl IntoResponse`。保持 `WRAP_HISTORY_UPDATE_LOCK` 串行、先异步调容且不拿 `persist_lock`，再 `spawn_blocking` 内持 `persist_lock` 更新开关/配置，不倒置锁序。保留 400/503、冲突 409、整理失败 500 不切换、配置写回失败 500 但运行时已生效。
- 核对后**不改** `src/admin/types.rs:474–489` 或 `get_wrap_history`：PUT 仍可选 `enabled/capacity`，GET 仍 `enabled/capacity/entryCount`（去重会话数），不暴露边界。`src/model/config.rs:318–323` 校验已引用 `crate::kiro::affinity::SLOT_BYTES`，自动按新宽度检查乘法，无需改配置字段、默认值、环境示例、路由、前端 API 或 hooks。
- `README.md:525–526,569`、`README.en.md:502–503,546` 同步替换“一次性/同号恢复”描述，说明边界前后推理、图与工具结果、失配全包、缓存条件、关闭与冷启动限制、新文件、48 B 和更新/淘汰条件。`web-ui/admin-ui/src/i18n/locales/zh.json`、`web-ui/admin-ui/src/i18n/locales/en.json` 的 `settings.wrapHistoryOnAccountSwitchDesc` 更新；`settings-panel.tsx` 已读取该键，无需改组件。建议文案：
  - 中文：「换号时将旧历史转为文本，移除其中的推理、签名和图片；同号续写保留此边界，后续消息正常回放。跨边界的工具结果转为文字。历史不匹配时重新包裹全部历史，缓存命中可能变化。」
  - English: “On account switch, send older turns as text without reasoning, signatures or images. Keep that boundary on later requests to the same account and replay newer turns normally. Tool results crossing the boundary become text. A mismatch rewraps all history. Cache hits may vary.”

## 7. 最小验证集

下列为拟加或扩展的模块内测试，均无参数、返回 `()`；同步用 `#[test] fn`，含文件/网络的用 `#[tokio::test] async fn`。仅使用合成消息、临时目录、现有依赖和 loopback，不连接真实上游。优先让同一组输入连续跑 switch → carry，避免两个独立手造 fixture 掩盖坐标错误。

| 文件、测试锚点 | 必须断言 |
|---|---|
| `src/kiro/provider/history_wrap.rs::tests`：在 `wrap_history_turns` 后加 `persistent_wrap_roundtrip` | 复用 `SessionStore`、`Tenant::anonymous`、`convert_request` 真实构造第 2/3/4/5 轮，分别有/无系统对。A 的推理明文、签名哨兵在第 2、3 轮两协议均消失，B 的新签名在第 3 轮两协议存在且恰一次，C 全包后 A/B 均消失，第 5 轮保留 C；回切 A 同样全包。按 §3.3 比较稳定样例前缀字节；带动态 system 的反例允许 U2 不同但 P 仍相同。 |
| 同文件 `persistent_wrap_tool_boundary` | 真实转换跨界并行调用、反序结果、错误和纯结果占位、附图，U2* 在两轮的文字和图一致；B2→U3 的调用/结果和再下一轮历史内配对按 ID 各出现一次。检查 Generate 两种 context 省略差异和 Create 的 `encrypted_content`、`function_call[_output]`。补晚到、重复、跨侧同 ID，断言重锚无孤立结构。 |
| 同文件 `persistent_wrap_reanchor` | `L=N` 有 current 结果、`0<L<N`、空/仅系统、等长编辑、换图或工具 ID、P 只变被隐藏 reasoning、仅 T 增长、切点不是 user、连续 user 与自动 OK 消失、连续 assistant。逐项核对 mode、实际 N/H、无签名泄漏、无空包；非法体仍是固定错误。旧 `wrap_history_turns/tools_and_images/excludes_reasoning/bad_shape` 各用 `Switch` 重跑。 |
| `src/kiro/provider/retry.rs::tests`：把 `wrap_history_switched_from` 更新为 `persistent_wrap_intent`，扩充 `wrap_history_finish_wrapped`，加 `persistent_wrap_repair_coordinates` | 未知、同号无边界、账号 0、同号有边界、不同号。用 `N=6,keep=2` 且原 `history[5]` 也有另一签名的完整请求，包后点名 5 只删原 9 对应的尾签名；另一条 B 签名保留。缺索引、重复下标、超预算、全包无可修，均无误认领。B 待确认 → C 全包成功不确认，先前已确认项保留；切回 B 的修复体成功才确认。原 `body_with_signatures` 缺完整会话字段，只适合原修复单测。 |
| `src/kiro/provider/tests.rs::tests`：`persistent_wrap_feedback` | 复用 `hammer_cred`、`create_hammer_provider`、`spawn_mock_upstream` 和 `base_url_override`。现有 mock 只收 headers，若要断言线缆体，在本测试内用同样 axum loopback 路由加 `String` body 提取并收集；用合法 v4 ID 替代 `hammer_request_body` 的 `conv-hammer-test`。用合成凭据、候选限制和脚本化状态验证 B 失败→C 成功、B 失败→A 成功、B carry 400→修复→200，普通与强灌至少各过一条。断言实际请求体、返回 `route` 和最终账号相符；2xx 不调用反馈或改报 refused/abnormal 不写，单独成功请求调用 `UpstreamFeedback::new(...).completed()` 才写；关开关走原体。 |
| `src/kiro/affinity.rs::tests`：扩充 `wrap_history_last_completed_only`、`wrap_history_ring_replay/recovery/wraparound/resize/resize_failure`，加 `persistent_wrap_v1_ignored` | `flush_writes` 后比较文件字节、槽、堆、revision、last_ts，连续同号同边界零写；同号同 N 新 H 写一次且重开、淘汰和缩容后取整条状态。测试同戳、残尾 1..47、CRC 位翻转、0 N 非零 H、正常哈希 0、坏 UUID/时间（测试这些字段时重算 CRC）、Unix 权限与拒链接。旧文件 0/32/96/160 B 单独或与 v2 共存，启动、追加、缩容后旧字节不变，不从旧文件建键。 |
| `src/admin/handlers.rs::tests`：更新 `wrap_history_admin_roundtrip`、`wrap_history_admin_resize`、`wrap_history_persist_failure` | 使用 v2 路径与 `.tmp` 阻断目录，传边界给 `on_completed`。`entryCount` 仍去重；调大原字节不动，调小重开后可查边界；整理失败、写回失败语义不变。重跑 `model::config` 的容量溢出与 env 回归。 |

**不要遗漏旧测试常量。** `affinity.rs` 的 `Completion { … }` 字面量补 `boundary`，`:1422–1424` 第二槽改从 `raw2[SLOT_BYTES..]` 取相对偏移；`:1651–1662` 第 9,999/10,000/10,001 条长度应为 479,952/480,000/480,000 B。`:1667–1710` 第 37 槽 `[1776,1824)`、38 槽 `[1824,1872)`、12 槽 `[576,624)` 均用槽号乘常量，不能沿用 1184 等硬编码。`admin/handlers.rs:1580,1619` 的 64/96 B 改为 `2/3 × SLOT_BYTES` 即 96/144 B，容量输入 32 **条**不是 32 字节，不改。改动同名测试的文件名和注释，保留原有时钟回拨、并发追加、旧 epoch 跳过、失败后可续写等覆盖。

旧测试名在表中按共同前缀简写。除表内用例，`src/kiro/affinity.rs::tests` 下 `test_completed_resets_throttle_streak`、`test_completion_on_other_account_takes_over_binding`、`test_completion_after_binding_expired_binds_without_rebind`、`test_unbound_session_prefers_family_account`、`test_family_hint_only_follows_completed_requests`、`test_binding_outranks_family`、`test_family_hint_expires_with_cache_ttl`、`test_unbound_session_landing_elsewhere_binds_without_hit` 仅在旧完成调用补 `None`，不改路由断言。`wrap_history_ring_clock` 的 `record_at` 同样补 `None`；`wrap_history_open_ring_refuses_symlink` 和其余 `wrap_history_*` 文件夹具统一改用新文件名，专门制造旧文件的测试除外。

## 8. 两步实施、hp 验证与回滚

以下为后续实施代理的完整文件清单；只修改所列已有文件，不新增或删除源码、依赖、配置项或管理端点。本文以外不改旧计划。两步同一版本发布，不在中间态部署。

| 步骤 | 文件与交付 | hp 容器定向验收 |
|---|---|---|
| 1. 状态、回传通道与 v2 文件 | `src/kiro/affinity.rs`、`src/main.rs`、`src/admin/handlers.rs`、`.gitignore`、`src/kiro/provider/api.rs`、`src/kiro/provider/retry.rs`、`src/kiro/provider/tests.rs`。实现 §4 的状态读写和 route 接线、§6 文件及调容，更新所有调用点与尺寸测试。过渡时 retry 用 `last_completed(...).map(\|s\| s.account)` 保持旧判定，route 暂传 `None`，测试直接注入边界验证反馈链；不发布此中间态。 | `cargo test kiro::affinity && cargo test admin::handlers && cargo test model::config` |
| 2. 部分包裹、重试修复与对外说明 | `src/kiro/provider/history_wrap.rs`、`src/kiro/provider/retry.rs`、`src/kiro/provider/tests.rs`、`README.md`、`README.en.md`、`web-ui/admin-ui/src/i18n/locales/zh.json`、`web-ui/admin-ui/src/i18n/locales/en.json`。接入真实边界、双缓存、修复与日志，替换过渡 `None`，补全 §7 回归并审阅第 2→3 轮实际体。 | `cargo test provider::history_wrap && cargo test provider::retry && cargo test persistent_wrap && cargo test kiro::create_response`；重建 Admin UI |

**仅后续在 hp 的隔离容器执行**，本机不编译、不格式化、不跑测试，本计划阶段也不创建容器。沿用之前的 Rust stable（rustfmt、clippy）及 Node 20、pnpm 9 容器流程：hp 用 `mktemp -d /tmp/persistent-wrap.XXXXXX` 创建本次专属工作目录，记录实际目录和两个唯一容器 ID；只同步受控源码及本次改动，不带配置、凭据、运行数据或 `.git`。临时目录内复用本次依赖缓存和 target，不挂载生产目录。先准备两套前端 dist 和依赖，步骤间只重建有变化的前端；依赖就绪后测试只需 loopback。以下命令分别在相应容器的仓库根目录执行：

```sh
# UI 容器；仅在临时副本中安装依赖
(cd web-ui/admin-ui && pnpm install && pnpm build)
(cd web-ui/user-ui && npm install && npm run build)
# Rust 容器；每步跑表中定向用例后再跑
cargo fmt --check && cargo clippy --all-targets && cargo test
```

检查定向测试命中数非零、全量无失败、clippy 无新增告警；记录已有基线问题，不为此无关重排。审阅 `git diff --check` 和文件清单，不回传 dist、node_modules、target、临时配置或锁文件噪声。不改 `Cargo.toml`、`Cargo.lock`、`docker-compose.yml`，不推送、不部署。**无论成功或失败都清理**：宿主侧用退出清理钩子按本次记录的容器 ID 移除测试与 UI 容器；确认路径是本次 `mktemp` 返回的目录再删除本次临时副本、日志及编译产物（含容器创建的文件），复查容器和目录均不存在。禁止全局 prune、通配删除或触碰 hp 正式数据目录。

回滚优先通过 `/api/admin/config/wrap-history-on-account-switch` PUT `{"enabled":false}` 并 GET 确认，核实配置写回与启动环境覆盖。新请求将恢复原体，**此时不再隔离旧签名**；已开始的请求按快照收尾。二进制降级时旧程序只用旧文件，旧记录可能陈旧；不要互换文件名或让两个版本并发写。重新升级前考虑中间版本期间产生的新历史，不能假定两套记录自动同步。

## 9. 需要用户拍板

暂无。
