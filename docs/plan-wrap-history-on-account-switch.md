# 换号续写时将历史转成文本：实施计划

核查基线：`refusal-guard`，HEAD `62458c3`，以下路径相对仓库根目录。本文只作设计；未在本机编译、测试或修改代码。

## 1. 实施结论与边界

**只在一次实际发送所选凭据 ID 不同于本会话上一次完整响应的凭据 ID 时，改写这一份发送体。** 首次、未知、同号、关闭、只有系统对或没有历史，都走原路径。保持现有选号、限额、失败分类、退避、会话 ID 和签名回放机制。**已确认：** 布尔开关 `wrapHistoryOnAccountSwitch` 默认 `false`；开启只有一种语义：包裹并删除历史推理明文和签名，历史图片只留省略提示。转换失败中止本次请求，不透传原包。上次完成账号用 `last-account.bin` 跨重启恢复：容量 `lastAccountCapacity` **默认 10,000 条，可热调**；未满追加，满后只覆盖最旧记录。调大不整理；调小立即保留最新 N 条并整理一次。

**已确认：** 若折叠历史 `toolUses` 后，本轮 `currentMessage` 有 `toolResults`，把这些结果按工具名文本化，按原顺序前置到本轮 `content`，删除结构化结果，保留本轮图片和 `tools`。不额外保留结构化尾轮。其他情况下不改本轮消息。

这是代理构造普通 user/assistant 消息的兼容策略，`<history>` 不是 Kiro 特殊协议，也不是服务端会话迁移。仓库里没有证明换号导致权限丢失或该改写能避免风控的证据。`src/kiro/provider/errors.rs::is_thinking_signature_invalid` 的注释甚至记录了跨账号真实签名可通过校验；签名校验成功与账号风险是两个问题。仍需遵循上游账号、额度和使用政策。

```mermaid
flowchart TD
    O[OpenAI 适配] --> P[post_messages_as]
    V[Anthropic /v1] --> P
    C[Anthropic /cc] --> X[convert_request / build_history]
    P --> X
    X --> G{SessionTicket 拦截?}
    G -->|是| L[本地响应 不选号 不更新完成记录]
    G -->|否| H[序列化 KiroRequest 并建立原始 PrefixProbe]
    H --> R[call_api_with_retry 快照开关 原始 route_keys 上次完成账号 A]
    R --> S[普通选号或 HammerPin 得到实际 ctx.id]
    S --> D{开启且已知 A 且本次不是 A?}
    D -->|否| N[原体或已有签名修复体]
    D -->|是| W[按需从原体生成一次文本历史]
    W -->|无可包历史| N
    W -->|有| T[仅供本次发送的包裹体]
    N --> F[按账号写 profileArn]
    T --> F
    F --> U[原生 Generate 或翻译 Create 后发送]
    U -->|可重试错误 仍用同一快照| S
    U -->|2xx| B[沿用原 ApiResponse]
    B --> E[流式或非流式读取并判定 ResponseOutcome]
    E -->|Completed| A[UpstreamFeedback.completed 更新绑定 前缀提示和上次完成账号]
    A -->|首次或账号改变| J[内存会话索引和最小时间戳堆]
    J -->|未满追加 满后覆盖最旧| I[last-account.bin 每条32字节 默认上限320KB]
    M[管理 PUT 校验容量] -->|调大| J
    M -->|调小| Q[文件写锁内取最新 N 条 写私有临时文件]
    Q -->|rename 成功后同时切换文件与索引| J
    Q -->|失败| Y[保留原文件 内存和容量 返回错误]
    I -->|启动截去半条 按时间戳和偏移重放| J
    J -->|查询不续期| R
    E -->|其他| Z[走原错误或拒答记账 不覆盖 A]
```

`src/openai/handlers.rs` 复用 `post_messages_as`；`src/anthropic/handlers/post_messages.rs`、`src/anthropic/handlers/post_messages_cc/mod.rs` 都在转换后、发送前拦截拒答并构造原始前缀探针。流式 `handle_stream_request` 调 `call_api_stream`，非流式 `handle_non_stream_request` 调 `call_api`，两者在 `src/kiro/provider/api.rs` 汇合到 `call_api_with_retry`。不改这四个公开调用参数，不给 MCP/WebSearch 的 `call_mcp_with_retry` 加此机制。真正进入对话 provider 的 `/compact` 也按同一规则处理，不能让它成为例外。

## 2. 换号判据与成功记录

### 2.1 为什么不能从绑定推断

`src/kiro/provider/core.rs::extract_route_keys_from_request` 取 `conversationState.conversationId` 和 `prefix_family`。前者由 `src/anthropic/converter/session.rs::derive_conversation_id` 按租户、客户端标识或 system + 排序工具名、首条消息角色及截断文本派生。只按非空 `keys.conversation` 查上次成功，不按前缀族、模型、API 类型、端点、当前轮询账号或 API Key 的 `bound_ids` 查。后者只是可选账号范围。同一前缀族可跨会话、跨租户共享，不等于上一轮属于该账号。模型或端点变了而 `ctx.id` 未变也不算换号。

`src/kiro/token_manager/{types.rs,manager/core.rs}` 中 `Placement` 描述 `acquire_for_request` 的结果与本次 **偏好** 的关系。`src/kiro/affinity.rs::preferred` 先找有效绑定，再查前缀族；`is_bound` 只看绑定。`on_routed` 在发包前就可能更新绑定（普通路径在 `retry.rs` 约 461 行；强灌在 `acquire_hammer_context` 内）。

| 信号 | 实际含义 | 不能作换号判据的反例 |
|---|---|---|
| `Preferred` | 选中偏好账号；有匹配的有效绑定时续期 | 第一次请求也可能命中别的会话提供的前缀提示；先前失败尝试也可能已改绑 |
| `Spilled` | 本请求内偏好在 `avoid_ids`，本次落到其他账号；有效绑定不续期 | 首次发送遇 429 后换号仍没有任何上一轮成功；无有效绑定时 `on_routed` 仍会建绑定 |
| `Fresh` | 无偏好，或实际未选偏好且不属于上述避让，例如候选过滤 | 可能是初次、过期回原号，也可能是旧号不再可用；可在发送前改绑 |
| `Binding.account` / `rebinds` | 5 分钟空闲 TTL 的路由偏好及其变化计数 | 连续上游限流达 3 次可解绑，局部失败也可留下新绑定；均不代表成功 |
| `HammerPin.ctx.id` | 强灌本轮粘住的凭据，可多次重用或释放 | 不是上次完成记录；与普通模式一样最终只看汇合后的 `ctx.id` |

### 2.2 新状态与更新位置

**修改 `src/kiro/affinity.rs`**：在 `Binding` / `FamilyHint` 旁新增独立的完成索引。下列是拟增接口，`Arc` 取 `std::sync::Arc`，短锁 `Mutex` 沿用 `parking_lot::Mutex`；文件锁用 Tokio，二者分开。

```rust
const SLOT_BYTES: usize = 32;
#[derive(Clone, Copy, PartialEq, Eq)]
struct Completion { key: u128, account: u64, ts_ms: u64 }
struct CompletionRing {
    capacity: usize, // 当前运行时上限，默认值来自 §5 的 default_last_account_capacity()
    epoch: u64,      // 每次缩容重排成功递增，用于拦截旧偏移写
    revision: u64,   // 每次 place 和容量变化递增，仅供整理时检查并发更新
    slots: Vec<Option<Completion>>, // 物理槽；损坏的完整槽留 None，不能挪动其后记录
    latest: HashMap<u128, usize>,   // 会话键 → 最新有效槽号
    oldest: std::collections::BinaryHeap<std::cmp::Reverse<(u64, usize)>>, // (时间戳, 槽号)
    tail: Option<tokio::sync::oneshot::Receiver<()>>, // 上次异步写的完成通知，不落盘
}
#[derive(Clone, Copy)]
enum SlotWrite { Append(usize), Overwrite(usize) } // 均携带选定的物理槽号
#[derive(Default)]
struct CompletionStore {
    ring: Mutex<CompletionRing>,
    last_ts: AtomicU64,                 // 当前进程的逻辑毫秒钟，不是业务计数
    disk: Arc<tokio::sync::Mutex<Option<std::fs::File>>>,
}
// Affinity 新字段，保留原 #[derive(Default)]
// completions: Arc<CompletionStore>
// wrap_history_on_account_switch: AtomicBool

// impl CompletionRing
fn new(capacity: usize) -> Self; // 非零；各容器空，不按上限预分配；epoch/revision 为 0
// impl Default for CompletionRing: fn default() -> Self，调用 Self::new(default_last_account_capacity())
fn count(&self) -> usize; // self.slots.len()，无需维护第二个可漂移的计数
fn get(&self, key: u128) -> Option<u64>;
fn place(&mut self, entry: Completion) -> SlotWrite; // 选槽并原子更新内存中的三个容器
// impl CompletionStore
fn record(self: &Arc<Self>, key: u128, account: u64);
fn next_timestamp(&self, now_ms: u64) -> u64;
// impl Affinity
pub(crate) fn last_completed_account(&self, conversation: &str) -> Option<u64>;
pub(crate) fn completion_status(&self) -> (usize, usize); // (capacity, latest.len())
pub(crate) fn wrap_history_on_account_switch(&self) -> bool;
pub(crate) fn set_wrap_history_on_account_switch(&self, enabled: bool);
```

- `last_completed_account` 用 §2.4 的 `conversation_key` 转成 `u128`，无有效键返回 `None`。`get` 从 `latest` 定位并读对应槽的账号，不续期。`completion_status` 在同一短锁内取容量与去重会话数。布尔开关按 `Relaxed` 读写。
- 在 `Affinity::on_completed_at(&self, keys: &RouteKeys, account: u64, now: Instant)` **函数开头、前缀族 `None` 早退之前**，对有效派生键调用 `self.completions.record(key, account)`。原 `now` 继续用于既有绑定与前缀提示。`on_routed`、`on_upstream_throttled`、`preferred`、`is_bound`、清理绑定都不写完成索引。关闭时仍记录映射变化，热开首个请求就有依据；关闭时发送逻辑不查索引、不作新请求体转换，保持原请求及响应字节。
- **只记录首次和账号变化。** `record` 在一个短锁内查旧账号，若同号直接返回（只退出 `record`，不跳过原有 `on_completed_at` 后续逻辑），不更新时间、不改堆、不写盘。首次或变化才取时间戳，调用 `place`，在同一短锁内确定写入先后（§2.4），释放锁后立即异步写盘。
- `count()` 是物理记录数，**不能用 `latest.len()` 判断满表**。若 `count < self.capacity`，`i = count`，执行 `slots.push(Some(entry))` 并选 `Append(i)`；否则弹出 `oldest.pop()` 的 `Reverse((_, i))`，只覆盖该 `i` 并选 `Overwrite(i)`。覆盖前若旧槽有值，**仅在 `latest.get(&old.key) == Some(&i)` 时删除旧键**，避免删掉同键更新的副本。两分支最后都 `latest.insert(entry.key, i)` 并把 `Reverse((entry.ts_ms, i))` 压入堆，递增 `revision`。堆中每个物理槽恰有一个节点，堆长始终等于 `count()`，`peek` 即最旧槽。
- **选用标准库小顶堆**。线性扫描虽简单，但默认满载每次变更都要在短锁内比较 10,000 个槽，容量调大后更多；只要支持“弹出最旧、插入新值”，`BinaryHeap<Reverse<_>>` 就不需要任意删除、懒清理或额外依赖。定位最旧 O(1)，变更 O(log n)，会话查询期望 O(1)。环形仅指满后循环复用有限槽位，**不是按物理下标依次取模**；无时间过期。
- 现有唯一生产更新链：`src/anthropic/stream/context/mod.rs::finish_at_eof` 或 `src/anthropic/handlers/nonstream.rs::handle_non_stream_request` → `src/anthropic/stream/outcome.rs::ResponseOutcome::report` → `src/kiro/provider/api.rs::UpstreamFeedback::completed` → `Affinity::on_completed`。**不用** `status.is_success()` / `token_manager.report_success`，后者仅拿到响应头。遵从既有 `Completed` 定义（包括有收尾理由的纯思考）；拒答、空响应、异常、截断、未完整消费且未回报的断流、本地拦截均不覆盖。这里定义的是代理观察到完成，不承诺客户端已收到每个字节。
- 并发：一个 provider 请求在重试前只读一次 A。重叠请求各自使用当时快照，后续请求看最近完成者，不把并发分支在等待中的成功接到旧请求上。没有可靠父消息指针，不能保证并发分叉的因果顺序，不加跨请求长锁。启动时恢复完成索引，不恢复 5 分钟路由绑定或前缀提示；淘汰、缺键、压缩改写首条导致 ID 变化时当未知，不从绑定猜测。

### 2.3 发送决策表

| 开关 / 已知上次完成 | 本请求实际尝试 | 应发送 | 何时更新 |
|---|---|---|---|
| 关 / 任意 | 任意 | 逐字节复用旧逻辑 | 完整成功且映射改变时才异步写一条 |
| 开 / 无，包括首次带完整导入历史 | A 失败 → B | 均不包；前一次尝试不是上一条响应 | B 完整完成后记 B |
| 开 / A | A 的不同端点，或 5 分钟后仍回 A | 原结构及有效签名，照常处理签名被拒 | 仅按原逻辑刷新路由绑定，不动环形记录 |
| 开 / A | 绑定过期、解绑、重启已恢复 A 或限制候选后直接 B | 包一次，前提是有非系统历史 | B 完成才记 B |
| 开 / A | A → B → B → C → A | 原、包、同一包、同一包、原或已修复；每次按当前账号写 ARN | 若都失败仍是 A |
| 开 / A | B 只返回 200 头后拒答或截断 | B 收到包，但不能接管 | 下一请求仍以 A 为基准 |
| 开 / A → B 已完成 | 下一轮仍选 B | 按需求恢复客户端提供的正常多轮及签名，不持久化包裹文本 | 有跨号旧签名再次出现的风险，见 §8 |

### 2.4 最终持久化方案：`last-account.bin` 未满追加、满后覆盖最旧记录

**路径和布局。** `src/main.rs::async fn main()` 在 `let affinity = kiro_provider.affinity();` 之后、路由创建前、Admin 条件之外，调用 `affinity.init_completion_ring(throttle_data_dir.join("last-account.bin"), config.last_account_capacity).await;`。复用同文件现有 `throttle_data_dir`（实际 `--config` 文件的父目录），默认 `./last-account.bin`，与 `refusal-audit/` 并列。容器挂载可写持久目录；同一路径限单进程写，不用多个副本共享一个文件。`.gitignore` 的 `# Runtime files` 段新增 `last-account.bin`、`last-account.bin.tmp`。

**文件从 0 B 开始，长度为 `count × 32`，上限 `capacity × 32`，默认 `10,000 × 32 = 320,000 B`（320 KB，312.5 KiB）。** 达上限且不调整容量时长度恒定。无文件头、版本字节或单独的写指针；启动不预分配、不补零。槽 `i` 的字节偏移为 `i × 32`，所有长度与偏移做 `checked_mul` 和受检类型转换。手工编码下列字段，不按 Rust 结构体的内存布局写文件。

| 槽内偏移 | 类型 | 内容 |
|---|---|---|
| `0..16` | `u128` 小端 | `uuid::Uuid::parse_str(conversation)?.as_u128().to_le_bytes()`。有无客户端会话标识都用 `derive_conversation_id` 的最终派生 UUID v4，不用原始 `metadata.user_id` 或正文作后备。 |
| `16..24` | `u64` 小端 | 实际凭据 `ctx.id`，不单凭 ID 为 0 判空。 |
| `24..32` | `u64` 小端 | Unix 毫秒时间戳；用于重放和定位最旧记录，不作过期判断。 |

只保存这三个字段。禁止记录 system、消息、其他摘要、签名、ARN、API Key 或账号密钥，不序列化其他亲和状态。全零的完整记录按无效槽处理，不是需要预先写入的空位。只用现有 `uuid`、Tokio 和标准库。

**新增方法**（除 `main` 接线外均在 `src/kiro/affinity.rs`，邻接 §2.2 的类型）：

```rust
fn conversation_key(conversation: &str) -> Option<u128>;
fn unix_ms() -> u64;
// impl Completion
fn encode(self) -> [u8; SLOT_BYTES];
fn decode(bytes: &[u8; SLOT_BYTES]) -> Option<Self>;
// impl CompletionRing
fn load(file: &mut std::fs::File, capacity: usize) -> std::io::Result<Self>;
fn rebuild(&mut self); // 从物理槽重建 latest 与 oldest；绝不改变物理下标
// 文件辅助函数
fn open_ring(path: &std::path::Path) -> std::io::Result<std::fs::File>;
fn write_slot(file: &mut std::fs::File, op: SlotWrite, entry: Completion, capacity: usize) -> std::io::Result<()>;
// impl CompletionStore
fn persist_slot(self: &Arc<Self>, op: SlotWrite, entry: Completion, capacity: usize, epoch: u64,
    previous: Option<tokio::sync::oneshot::Receiver<()>>,
    done: tokio::sync::oneshot::Sender<()>);
// impl Affinity
pub(crate) async fn init_completion_ring(&self, path: std::path::PathBuf, capacity: usize);
```

**启动读取。** `init_completion_ring` 在接收请求前执行一次。取得 `Arc::clone(&store.disk).lock_owned().await`，把文件锁的 owned guard 移入 `spawn_blocking` 完成 `open_ring`、`CompletionRing::load` 和句柄安装。启动等待这一项 IO 完成再提供服务，避免回放覆盖实时更新。`Affinity::new()` 不默认碰磁盘。

1. `open_ring` 用 `OpenOptions::new().read(true).write(true).create(true).truncate(false)`；Unix 创建即 `mode(0o600)`，已有文件亦检查并收紧权限。**不要设置 `append(true)`**：同一文件句柄满后需要 seek 到中间覆盖。文件不存在就创建空文件，空文件返回空索引，`count=0`。
2. `load` 读 `metadata().len()`，保留 `keep = (len / 32) × 32` 字节。仅在尾部残缺时 `set_len(keep)` 截掉不足一条的尾巴。**不得按新容量直接截断文件**，环形覆盖后最新记录可能位于尾部。顺序解码全部 `count = keep / 32` 个物理槽；全零、非法 UUID v4、时间戳为 0 或非法极端值的整槽告警后在 `slots` 对应位置放 `None`，不进入 `latest`，但计入物理长度并以 `(0, i)` 进入堆，满表后优先复用。不加校验字段，不能承诺检测所有等长损坏。文件读失败或线程任务异常时脱敏告警，不用空表覆盖不可读文件；本进程仍可用配置容量的内存索引。
3. `rebuild` 按 **`(ts_ms, i)` 升序** 排列有效槽号，依据此顺序将 `key → i` 依次插入 `latest`，同键后者覆盖前者。槽号与偏移同序，因此时间戳相等时偏移大的记录在后。只排临时索引，不能排序 `slots` 或改动文件。另以全部 `Reverse((ts_ms, i))` 用 `BinaryHeap::from` 建堆，同戳时优先淘汰偏移小的槽。空表无最旧槽；未满时即使有最旧槽也始终写文件末尾。
4. 启动顺序读取与建堆 O(n)，按临时槽号排序重放 O(n log n)，`n` 是文件原有物理条数。启动发现 `n > capacity` 时（手改文件或环境覆盖调低）按 §2.6 只整理一次，先以 `n` 为旧容量载入全部记录，成功才切到新容量；整理失败告警并保留原文件和旧有效容量，GET 返回实际容量，禁止用小上限错误寻址。`n ≤ capacity` 直接采用配置容量，不整理。重放不调用 `record`。

**实时写与并发。** 同一进程只使用一把 `tokio::sync::Mutex<Option<File>>` 保护文件打开、启动读取、定位及写入。查询走内存，不等文件锁。

1. `unix_ms()` 用 `SystemTime::now().duration_since(UNIX_EPOCH)` 转毫秒，时钟早于纪元按 0 兜底。`last_ts: AtomicU64` 在本进程起始为 0。仅在 §2.2 的内存短锁内调用 `next_timestamp(now_ms)`，取 `max(now_ms, last_ts + 1)` 并写回，`load/store(Relaxed)` 由同一短锁串行保护；加法防溢出。同毫秒或进程内回拨仍严格递增。时间戳、内存槽、映射与堆在同一临界区更新，不承诺跨进程严格递增。
2. **保证追加顺序。** 独立调度的异步任务不保证按分配槽号的顺序获得文件锁。`record` 持短锁选槽时创建 `let (done, rx) = tokio::sync::oneshot::channel(); let previous = ring.tail.replace(rx);`，将 `op`、`entry`、选槽时的 `capacity` 和 `epoch`、两端通知交给 `persist_slot`。解锁后立即启动异步任务，先等 `previous` 完成（前一任务已退出也继续），再 `lock_owned().await`，把文件锁的 owned guard 移入 `spawn_blocking`，在文件锁内短暂读取当前 `epoch`，相同才写，否则该操作已由缩容整理吸收，跳过旧偏移。成功、错误或取消均需释放通知端，不能让后续写永远等待。这样最后一次追加先于第一次覆盖。内存锁不跨 `.await`，完成回调不等待文件写入；未初始化磁盘的同步单测只更新内存。
3. **一次定位，一条写入。** `Append(i)`：要求 `i < capacity`，`seek(SeekFrom::End(0))` 的返回值必须为 `i × 32` 且小于 `capacity × 32`；`Overwrite(i)`：要求文件已达到选槽时的上限、`i < capacity`，`seek(SeekFrom::Start((i * SLOT_BYTES) as u64))` 到选定槽。两者都只调用一次 `write_all(&entry.encode())` 写 32 B。不能在异步任务中再取当时的堆顶。调大前已分配的写仍按旧容量依次收尾，无需重排。不攒批，不调用 `fsync`、`sync_all` 或 `sync_data`；正常请求不重写全表。
4. **失败处理。** 写入错误、任务异常只记脱敏告警，不回滚内存、不影响客户端。若之前的尾写失败导致文件长度与所分配的偏移不符，禁止越过末尾打洞或覆盖其他记录；告警并暂停对错位文件的写入，待重启时截去残尾并重新加载。已正常写出的文件在重启后直接恢复。
5. **已确认的崩溃边界。** 无积压且前次写成功时，进程崩溃通常最多影响正在写的 1 条；半截追加在下次启动截断，原地覆盖非原子，可能留下旧值、新值或等长损坏记录。并发排队、磁盘故障或强杀时未写出的项可能更多，不强制同步也不保证掉电只损失一条。恢复后新键未知则不包，读到旧账号可能漏包或多包。不加 dirty 标志。

### 2.5 文件增长与逻辑写入量

只统计首次建键和账号变化。按默认容量，前 10,000 次有效写入每次使文件增长 32 B，长度依次为 0、32、64、…、320,000 B；之后每次只更新最旧槽的 32 B，文件长度不变。设每秒实际变化数 `λ`，应用层写量为 `32λ B/s`、`2,764,800λ B/天`，无周期性大块重写。仅缩容另有一次至多 `新容量 × 32` 字节的整理写，需预留同等临时空间。

| 变化数/秒 | B/s | 日写入量（十进制） |
|---:|---:|---:|
| 0 | 0 | 0 |
| 1 | 32 | 2.76 MB |
| 10 | 320 | 27.65 MB |
| 100 | 3,200 | 276.48 MB |
| 1,000 | 32,000 | 2.76 GB |

这是逻辑写入量，不是 SSD 实测写量；文件系统页、元数据和挂载卷会改变物理写放大。定长覆盖无需重写其他键，也无需额外维护跨桶恢复顺序。`Cargo.toml` 没有 SQLite 依赖，不为这张定长表引入 `rusqlite`、C 编译或 musl 链接负担。二进制不可直接阅读；§5 的管理 GET 返回当前开关、容量和有效会话条目数，不导出键或映射。

### 2.6 容量热调整：调大不整理，调小先写成功再切内存

**新增于 `src/kiro/affinity.rs`**，与 `CompletionRing::rebuild` 和 `Affinity::init_completion_ring` 相邻。容量按物理记录数计，保留最新 N 条**记录**，不是 N 个不同会话；旧记录被淘汰而同键仍有保留记录时仍可查询。

```rust
// impl CompletionRing
fn retained(&self, capacity: usize) -> Self; // 生成候选槽、latest、oldest，不修改原表
// 私有：创建同目录临时文件并写入全部候选有效槽，返回可读写句柄
fn stage_ring(tmp: &std::path::Path, candidate: &CompletionRing) -> std::io::Result<std::fs::File>;
// impl Affinity；仅在 spawn_blocking 内调用
pub(crate) fn resize_completion_ring(&self, path: &std::path::Path, capacity: usize) -> std::io::Result<()>;
```

1. **锁序。** 管理 PUT 在 `spawn_blocking` 内持有 `AdminState.persist_lock`，再由 `resize_completion_ring` 取得 `store.disk.blocking_lock()`（和普通写同一把锁），再短暂取得 `store.ring.lock()`。不要在异步执行器线程直接 `blocking_lock()`。启动调整没有 Admin 锁，使用同一整理逻辑，初始化阶段若已持有文件锁应先释放再调用，不能重入。普通 `record` 释放内存锁后才启动磁盘任务，不形成锁环。
2. **不减容。** 相同容量不动索引和文件；调大只修改 `ring.capacity` 和 `revision`，保持原槽号、堆、文件句柄、`epoch` 与文件长度不变。新请求继续在末尾增长到新上限。无需按新容量预留空间。
3. **调小。** 在文件锁内取得物理槽快照和 `revision`，释放内存锁；`retained` 对有效记录按 `(ts_ms, 原槽号)` 升序排列，取最后 `min(N, 有效记录数)` 条，以旧到新紧密排列并重建 `latest` 与堆，保留时间戳及并列先后。即使计数尚未超过新上限，显式调小也只整理这一次。不能先改运行时容量、弹堆或截原文件。
4. **准备与提交。** 参考 `src/anthropic/refusal_audit.rs::{write_private,Store::save_index}`。`stage_ring` 在同目录以 `create_new(true)`、读写、Unix 创建即 `mode(0o600)` 打开 `last-account.bin.tmp`，清理本实例遗留临时文件，按候选顺序 `write_all` 并 `flush`，长度严格为 `保留条数 × 32`。再次取得内存锁；若 `revision` 不同则丢弃候选和临时文件，用最新快照重试一次；再冲突返回 `WouldBlock`（Admin 409，请重试），不提交陈旧状态。
5. **先磁盘再内存。** 版本一致时在文件锁与短暂内存锁下 `std::fs::rename(tmp, path)` 同目录原子替换。成功后直接把临时文件的读写句柄转为当前句柄（不再写旧 inode），把最新 `tail` 转移到候选，令 `epoch` 和 `revision` 在旧值上各递增一次，原子替换整个内存索引，再释放锁。旧任务因 `epoch` 不同而跳过；新任务用新偏移。`last_ts` 不回退。rename 后不再做会导致内存切换失败的分配或重开。
6. **失败策略。** 临时写、权限、冲突或 rename 失败则删除临时文件，原文件、内存及原容量不变，旧写任务照常继续，不原地覆盖降级。整理失败不写 `config.json`。配置写回与二进制替换不是跨文件事务，整理成功而配置写回失败的语义单独见 §5。整理成功后，已无任何记录保留的会话立即变为未知；新请求重新读索引，已开始重试的请求仍用旧快照。

## 3. 纯转换：从 Kiro JSON 到 Kiro JSON

**新增 `src/kiro/provider/history_wrap.rs`**；**修改 `src/kiro/provider/mod.rs`** 在 `mod headers;` 附近声明私有 `mod history_wrap;`。使用现有 `src/kiro/model/requests/{kiro,conversation,tool}.rs` 的类型，既不改变客户端 `messages`，也不把私有标志序列化到上游。输入限于本仓库 `serde_json::to_string(&KiroRequest { ... })` 的内部协议，不是任意外部 JSON 透传器。

```rust
pub(super) struct WrappedRequest {
    pub(super) body: String,                  // 写入账号 profileArn 之前
    pub(super) stats: WrapStats,
    pub(super) route_keys: crate::kiro::affinity::RouteKeys,
}
#[derive(Clone, Copy)]
pub(super) struct WrapStats {
    pub(super) messages: usize, pub(super) chars: usize,
    pub(super) omitted_images: usize, pub(super) current_results: usize,
}
pub(super) fn wrap_history(body: &str) -> anyhow::Result<Option<WrappedRequest>>;
fn system_pair_len(history: &[Message]) -> usize;
fn render_history(history: &[Message], names: &mut HashMap<String, String>) -> (String, usize);
fn render_result(result: &ToolResult, names: &HashMap<String, String>) -> String;
fn prepend_current_results(current: &mut UserInputMessage, names: &HashMap<String, String>) -> usize;
fn escape_payload(text: &str) -> String;
fn render_arguments(input: &serde_json::Value) -> String;
```

### 3.1 找到系统对，不丢首轮

1. 仅在切号分支解析成 `KiroRequest`。`ConversationState.history` 为空时会跳过序列化，反序列化默认 `[]`。`system_pair_len` 返回 `2` 或 `0`。**真实系统对占 `[0]`、`[1]` 两个元素，不是一个，也不是 `OK`**。`src/anthropic/converter/history.rs::build_history` 在非空稳定系统文本、单独注入 thinking 前缀或 GPT 引导语时，会用 `HistoryUserMessage::new` 与 `HistoryAssistantMessage::new(HistoryAssistantMessage::SYSTEM_ACK)`。`SYSTEM_ACK` 是 `I will follow these instructions.`，直接引用常量。明确要求首条为无图片、无工具上下文的 user，次条为该固定内容且 `message_id`、`tool_uses`、`reasoning_content` 全为 `None` 的 assistant。普通 assistant 即使文字相同也有确定性 `messageId`；尾部孤立 user 自动补的才是 `OK`。不要按 `req.system.is_some()`、字符串前缀、固定跳过两条或 `OK` 猜。无系统对时从下标 0 开始全部包裹；测试锁定 converter 与识别器契约。
2. 若 `history.len() == keep` 返回 `Ok(None)`，调用方仍用未重序列化的原路径，不增补空标签。正常 converter 在没有历史调用时已过滤当前孤立结果。若发现内部体存在不可能的无历史但有结构化结果，按输入契约异常处理，不发孤立结果。
3. 对 `history[keep..]` 顺序渲染，计算 `messages = history.len() - keep`（Kiro 元素数，不是客户端块数或对数），`chars = text.chars().count()`（含两侧标签、分隔符，不含 JSON 转义和本轮结果）。`history.truncate(keep)`，依次 `push(Message::user(text, current.model_id.clone()))`、`push(Message::assistant("OK"))`。两者复用原生构造器，历史 user 带 `origin: AI_EDITOR` 和正确模型；不伪造消息 ID、不注入工具和推理。系统对不改内容、不重建，不移动动态 `<system-reminder>`。
4. `prepend_current_results` 见下；`conversationId`、`agentContinuationId`、`agentTaskType`、`chatTriggerType`、`additionalModelRequestFields`、当前模型/来源/工具及其他原始字段保持原义。序列化回 `String`，用 `KiroProvider::extract_route_keys_from_request(&body)` 取新键并校验会话不变。**已确认：转换出错中止请求，不透传原包。** JSON/结构/会话校验失败返回固定文案的 `Err`，不得带原文、serde 的敏感值或错误体，不把转换错误算成凭据故障。沿用 `src/anthropic/handlers/error.rs::classify_provider_error` 的通用 502 `api_error` 或已发头后的 SSE error，直接结束本次 provider 调用。将来 `KiroRequest` 增加字段须同步做 round-trip 测试，不能假定 typed serde 会保留未知字段。

### 3.2 文本黄金格式

`render_history` 返回 `(包裹正文, 历史省略图片数)`，按 Kiro 元素顺序逐条输出。换行用 LF、结尾不再补空行，角色独占一行；历史工具结果先于该条用户正文，assistant 正文先于调用，符合 `src/kiro/create_response/request.rs::{push_user_items,push_assistant_items}`。示例（最后一个调用的结果在本轮）：

```text
<history>
[User]
读配置
[Assistant]
[Tool Call: Read]
{"path":"a.json"}
[User]
[Tool Result: Read]
{"port":8080}
再看 b.json
[Assistant]
[Tool Call: Read]
{"path":"b.json"}
</history>
```

- user 读 `userInputMessage.userInputMessageContext.toolResults[]`、`content`、`images`；assistant 只读 `assistantResponseMessage.content` 和 `toolUses[]`。`toolUseId → name` 映射按遍历更新，结果只有 ID，不能从 `tools` 列表顺序猜名称。并行调用按 ID 还原，重用 ID 取最近在前的调用，缺失/空名用 `unknown`。工具名转义换行、`]` 和标签定界符，不当角色名使用。调用参数 `render_arguments`：对象/数组/标量用紧凑 JSON；字符串若已是合法 JSON，解析后紧凑输出一层，否则按 JSON 字符串编码，不能丢参或双重编码对象。`toolUses` 缺参数的客户端输入已被 converter 归为 `{}`。
- `render_result` 取 `content[].text` 按 LF 拼接，不直接序列化整个块；`status == "error" || isError` 明示 `[error]`，空数组、无文字或仅空白输出 `(empty result)`。保留普通正文空格及换行；`" "` 的 assistant 占位、确有结果时整条恰为 `(tool result above)` 的 user 占位不重复写。不要在真实正文中做子串删除。无正文、工具或图片可展示时，保留角色和 `(no visible content)`。连续/不完整角色序列按输入顺序渲染，不能用 `chunks_exact(2)` 丢尾项。
- `escape_payload` 对不可信文本中的 `&`、`<`、`>` 做实体转义，独占行伪角色/工具标记加引用前缀；参数 JSON 中的 `<`、`>`、`&` 用 JSON Unicode 转义保持可解析，不能转义模板生成的唯一外层标签。工具结果与历史均是数据，不额外生成 system 指令。此边界只能减少标签冲突，不是安全隔离。不要全局正则删除普通文本中的 `signature` 字样或业务 JSON 的同名参数。
- `src/anthropic/converter/history.rs::{convert_assistant_message,merge_assistant_messages,push_assistant_turn}` 已把可回放推理放入 `reasoningContent.reasoningText.{text,signature}`，并清理已识别的文本化思考。新渲染器只白名单读取上述可见字段；不输出 `thinking` / `reasoning_content` / `reasoningContent` 块、签名、推理文本、`messageId` 或原始消息 JSON。既防止把私有推理变成用户可见材料，也避免再次被当指令。不能承诺识别客户端已经手写在普通 `content` 中的推理或损坏的文本化标记。系统 thinking 控制标签、顶层生成参数不是历史推理，保留。
- 图片：`src/anthropic/converter/message.rs::{process_message_content_with_tool_filter,extract_tool_result_content}` 将顶层图片和工具结果图片按顺序平铺到同条 `userInputMessage.images[] = {format, source:{bytes}}`（base64），工具结果里可留 `[Image n attached from tool_result …]`。**已确认：历史图片只留省略提示。** 每条有图的历史 user 写 `[Historical images omitted: N]`，将该条匹配原工具 ID 的既有 attached 占位改为 omitted，不能暗示图仍在本轮；保留原有无法转发的 omitted 提示。**本轮图片及其编号原样保留**。PDF 在转换阶段已是普通文本，照常引用。

### 3.3 本轮工具结果（已确认）及双 API 验收

`src/anthropic/converter/convert.rs` 第 8–11b 步在**原历史**上校验工具配对、移除孤立调用、补占位工具并建立 `currentMessage.userInputMessage.userInputMessageContext`。包裹会消去所有结构化 `toolUses`，此后直接保留本轮 `toolResults` 将破坏配对。不能重新执行过滤器把结果丢掉。

`prepend_current_results` 在仍持有调用名映射时 `std::mem::take(&mut current.user_input_message_context.tool_results)`，空则直接返回 0；用同一 `render_result`（保留本轮已附图的说明）逐条渲染，以 LF 连接，再用空行接原 `current.content`。若整段仅为 converter 占位或空白就只留结果。不要改真实正文、动态提醒、`images` 和全部 `tools`（包括占位定义）；结果数组为空后 serde 自动省略 `toolResults`，`userInputMessageContext` 仍在，必要时为 `{}`。返回结果条数。示例本轮 `content`：

```text
[Tool Result: Read]
port=9000

比较这两个端口。
```

| 发送 API | 应验证的具体结构 |
|---|---|
| `GenerateAssistantResponse` | 重新反序列化 `KiroRequest` 成功。`history = [原系统 user, 原 SYSTEM_ACK, 文本 user, OK]`，无系统则只剩后两项；`currentMessage` 仍是 user，内容非空。无结构化历史调用、结果、推理或孤立本轮结果。保留 agent、模型、工具和 ARN 规则。 |
| `CreateResponse`（默认，runtime 端点） | 仍在 `to_create_response_request(&kiro_body, agent_mode)` 翻译；它反序列化 `KiroRequest`，按枚举逐条展开历史再追加当前消息，不要求固定对数，也不单独抽取 system。预期 `input` 角色 `user, assistant, user, assistant, user` 或 `user, assistant, user`；本轮图片映射到 `input_image`。没有 `type:reasoning`、`encrypted_content`、`function_call` 或孤立 `function_call_output`。顶层 `reasoning`（生成配置）、`tools`、`metadata`、`origin`、`profileArn` 和头仍遵守原翻译。 |

不修改两套协议模型或 `to_create_response_request` 生产逻辑。离线测试能证明本仓库类型、展开和配对契约，不等同于真实上游接受度或模型效果验证。

## 4. 重试接线、签名修复与路由前缀

### 4.1 `src/kiro/provider/retry.rs`：在共用发送点选请求体

保持 `KiroProvider::call_api_with_retry(&self, request_body: &str, is_stream: bool, is_compact: bool, bound_ids: &[u64]) -> anyhow::Result<super::ApiResponse>` 不变。新增纯判定 `fn switched_from(previous: Option<u64>, credential_id: u64) -> Option<u64>`，相同/未知返回 `None`，不同返回旧 ID，不能用 0 当哨兵。

1. 函数入口快照 `enabled = self.affinity.wrap_history_on_account_switch()`；在现有 `let route_keys = Self::extract_route_keys_from_request(request_body)` 后、`for attempt in 0..` 前，开启且键有效时读 `previous = self.affinity.last_completed_account(&keys.conversation)`，否则 `None`。模型探测、`preferred`、软限额及整次选号均基于原请求键。新增局部 `let mut wrap_cache: Option<Option<WrappedRequest>> = None;`（未算 / 无可包历史 / 有包）和 §6 的日志去重变量。开关变更只影响下一次 provider 调用，不在重试中途切换语义。
2. 普通和强灌路径汇合后 `let cred_id = ctx.id`，等端点选定，在 `let url = self.base_url_for(...)` 后、`Self::rewrite_profile_arn` **之前**（约 549–551 行）按以下伪代码取借用。失败或转回 A 时不复用 B 的有效体。不要修改 `acquire_hammer_context`、`HammerPin`、`on_routed` 或路由候选。

```rust
let from = switched_from(previous, cred_id);
if from.is_some() && wrap_cache.is_none() {
    wrap_cache = Some(wrap_history(request_body)?);
}
let wrapped = from.and_then(|_| wrap_cache.as_ref().and_then(Option::as_ref));
let current_body = match wrapped {
    Some(w) => w.body.as_str(),
    None => signature_repair.body.as_deref().unwrap_or(request_body),
};
let kiro_body = Self::rewrite_profile_arn(current_body, &ctx.credentials);
```

包裹从原始 `&str` 派生；当前修复只删推理，转换根本不读推理，因此缓存不随修复失效。切回 A 必须沿用修复进度。只缓存账号无关、未翻译的包，不缓存有效 ARN、请求头或 CreateResponse 请求。`rewrite_profile_arn` 本来就会经 `Value` 重写，关闭时不能先解析再输出“等价 JSON”。无需用文本中是否已有 `<history>` 判断幂等。

3. 保持 `match self.upstream_api()`、请求头、client、限额和 permit 顺序。只有两个 permit 均取得、即将 `.post(...).send()` 时记录包裹尝试（§6）。局部失败和排队不冒充发包。构造 `UpstreamRoute` 时，包裹尝试用 `Some(w.route_keys.clone())`，否则 `route_keys.clone()`，不要覆盖循环外的键。**包裹体只在 `retry.rs` 内部使用，不外传**；没有新增下游消费者，`ApiResponse` 和 `UpstreamRoute` 不加字段，不改 handler 解构及用量结算。
4. `400` 分支保留 profileArn 缺失处理优先级；给 `Self::is_thinking_signature_invalid(...) && signature_repair.advance(...)` 加最前置 `wrapped.is_none()`。包裹体不含可剥签名，若仍报错走原 `UpstreamRejected`，不拿压缩后的下标修原体、不扩配额、不自动回退原文。`rejected_history_index`、`strip_history_reasoning_at`、`strip_history_reasoning`、`rewrite_profile_arn` 实在 `src/kiro/provider/errors.rs`，不是 `core.rs`，本次不改。
5. 保留 `SignatureRepairState::finish(self) -> SignatureRepair` 的原行为；新增 `fn finish_wrapped(self) -> SignatureRepair`，只返回 `self.outcome`，不把仍在 `unconfirmed` 的签名认作坏签名。按最终 `wrapped.is_some()` 二选一。A 先收到签名拒绝、随后换到 B 包裹成功，B 的响应不能验证 A 的待确认删除；此前原路径已经确认的 `rejected` 和真实 `stripped_all` 保留。主动包裹绝不伪造 `stripped_all = true`，不进入拒绝缓存、不算 `invalid_turns`。未包裹路径的预算、重试和 `finish` 必须完全不变。

### 4.2 缓存和路由前缀的边界

- **真实上游前缀**：换账号本就不能复用 A 的缓存；在 B 上，原系统/工具开头仍有机会共享，包裹起点后的内容改变。下一轮 B 恢复多轮也不会完整命中这次的包。不要声称整段必然全失效或节省费用。
- **路由前缀族**：`src/kiro/provider/core.rs::prefix_family` 只摘要 `current.modelId + current.context.tools + history[0]`（实际路径为 `userInputMessageContext.tools`），**有系统对且其首项未变时族通常不变**；无系统对时 `history[0]` 变成文本，族变；空历史为 `None`。按 §4.1 对实际包计算一次新键用于完成反馈，避免把 B 错记为已缓存原首轮；选号仍用原键。绑定、限流、完成索引只依赖不变的 conversation。不上报额外一次 `on_routed` 或 `on_completed`。
- **用量估算**：不重算包裹后的用量前缀，不改 `src/cache/` 或 `src/anthropic/handlers/`。两个入口的原始探针和推理回放统计继续沿用，误差见 §8。`post_messages.rs` 的可选 `dump_kiro_request_body` 在 provider 之前，记录的是**转换后、换号处理前**的敏感体，不是最终线上发送证据；不新增 dump。

## 5. 配置、热更新和管理界面

**已确认：使用布尔开关，默认关闭；`lastAccountCapacity` 可配置，默认 `10000` 条。** 不提供保留 thinking 明文的档位。容量独立于发送开关，关闭时也能调整。运行期不引入全局可变单例。

| 文件 | 锚点、接口与行为 |
|---|---|
| `src/model/config.rs` | 在 `Config.refusal_guard` 附近新增 `#[serde(default)] pub wrap_history_on_account_switch: bool` 和 `#[serde(default = "default_last_account_capacity")] pub last_account_capacity: usize`（已有 `rename_all = "camelCase"`）。新增 `pub(crate) fn default_last_account_capacity() -> usize { 10_000 }`，`impl Default for Config` 同步设 `false` 和该默认值。`Config::load` 与 `Config::apply_env_overrides(&mut self) -> ()` 的校验、告警见下，更新环境变量注释。 |
| `src/main.rs` | 在 `main` 的日志初始化后、现有 `removed_settings()` 告警旁检查无效容量标记，只告警一次；按 §2.4 将最终 `config.last_account_capacity` 传给初始化函数。 |
| `src/kiro/provider/core.rs` | `KiroProvider::with_proxy(token_manager: Arc<MultiTokenManager>, proxy: Option<ProxyConfig>) -> Self` 在 `token_manager` 被移入结构体前创建 `Arc::new(Affinity::new())`，调用 setter 写入 `token_manager.config().wrap_history_on_account_switch`，替代当前内联初始化；`new` 已转调此处。 |
| `src/admin/types.rs` | `RefusalGuardConfig` 旁新增 `#[derive(Debug, Deserialize)] pub struct SetWrapHistoryRequest { pub enabled: Option<bool>, pub capacity: Option<usize> }`；新增 `#[derive(Debug, Serialize)] #[serde(rename_all = "camelCase")] pub struct WrapHistoryResponse`，三个字段的 JSON 名和 Rust 类型分别为 `enabled: bool`、`capacity: usize`、`entryCount: usize`（Rust 字段用蛇形名称）。`entryCount` 取去重会话数，不是物理槽数或包裹累计次数。 |
| `src/admin/handlers.rs` | `get_refusal_guard` 附近新增 `pub async fn get_wrap_history(State(state): State<AdminState>) -> impl IntoResponse`，读 `state.affinity` 的开关和 `completion_status()`，返回 `Json(WrapHistoryResponse { ... })`；新增 `pub async fn set_wrap_history(State(state): State<AdminState>, payload: Result<Json<super::types::SetWrapHistoryRequest>, axum::extract::rejection::JsonRejection>) -> impl IntoResponse`，按下述顺序校验、热更新并持久化。两者若未注入 `affinity` 返回 503 `AdminErrorResponse::internal_error`，不谎报关闭。 |
| `src/admin/router.rs` | `handlers::{...}` 导入上面两个函数，`create_admin_router(state: AdminState) -> Router` 的 `protected` 链、`/config/refusal-guard` 旁挂 `.route("/config/wrap-history-on-account-switch", get(get_wrap_history).put(set_wrap_history))`。完整路径 `/api/admin/config/wrap-history-on-account-switch`，沿用管理密码认证。 |
| `web-ui/admin-ui/src/api/credentials.ts` | `getRefusalGuard` 邻近新增 `export interface WrapHistoryState { enabled: boolean; capacity: number; entryCount: number }`、`export type WrapHistoryUpdate = { enabled?: boolean; capacity?: number }`、`getWrapHistoryOnAccountSwitch(): Promise<WrapHistoryState>`、`setWrapHistoryOnAccountSwitch(payload: WrapHistoryUpdate): Promise<{ success: boolean; message: string }>`；现有 `api.get` / `api.put` 相对路径 `/config/wrap-history-on-account-switch`，PUT 发送 `payload`，返回 `data`。 |
| `web-ui/admin-ui/src/hooks/use-credentials.ts` | 导入 API，新增 `useWrapHistoryOnAccountSwitch(): UseQueryResult<WrapHistoryState, Error>`，键 `['wrapHistoryOnAccountSwitch']`；`useSetWrapHistoryOnAccountSwitch(): UseMutationResult<{ success: boolean; message: string }, Error, WrapHistoryUpdate>`，仿 `useSetDebugLogs` 在 **onSettled** 失效同一键，失败也重读生效值。沿用现有写法让 TS 推断返回类型即可。 |
| `web-ui/admin-ui/src/components/settings-panel.tsx` | `SettingsPanel({onOpenThemeSettings, onOpenChangelog}: SettingsPanelProps): React.JSX.Element`（两个 prop 均为 `() => void`）中紧邻 `useRefusalGuard` 增两 hook。`settings.capService` 拒答行下增加容量数字输入和保存按钮，仿 `refusal-log-page.tsx` 保留条数输入。用本地字符串草稿，未编辑时显示 GET 容量；`min=1`、`step=1`，仅正安全整数且值变化才允许保存，`onClick: () => void` 只提交 `{ capacity }`，提交结束清草稿并回读。另用 `Row` + `Sw` 显示开关，`on={!!data?.enabled}`，`onToggle: () => void` 只提交 `{ enabled: !data.enabled }`。加载、读取失败或提交中禁用两项；读取失败显示 `common.loadFailed`。成功 `toast.success(d.message)`，失败 `toast.error(extractErrorMessage(e))`。不新增页面或轮询。 |
| `web-ui/admin-ui/src/i18n/locales/zh.json`、`web-ui/admin-ui/src/i18n/locales/en.json` | 在 `settings.refusalGuard*` 旁分别补 `settings.wrapHistoryOnAccountSwitch`、`settings.wrapHistoryOnAccountSwitchDesc`、`settings.lastAccountCapacity` 和 `settings.lastAccountCapacityDesc`，文案见下。 |
| `config.example.json`、`server.env.example` | 前者加 `"wrapHistoryOnAccountSwitch": false`、`"lastAccountCapacity": 10000`，后者加注释示例 `# WRAP_HISTORY_ON_ACCOUNT_SWITCH=false`、`# LAST_ACCOUNT_CAPACITY=10000`，不改实际部署配置。 |
| `README.md`、`README.en.md` | 在 `forwardSuggestionMode` 邻近的配置表、JSON 示例、热更新表补两个键名、环境覆盖、默认值、一次性包裹、工具与图片差异、`last-account.bin` 从空文件增长到 `容量 × 32 B`（默认 320 KB）后覆盖最旧记录、调大不整理及调小立即淘汰、持久卷要求、跨重启恢复与非强同步边界、缓存成本和取证范围。 |

**启动校验。** `Config::load<P: AsRef<Path>>(path: P) -> anyhow::Result<Self>` 读取 `content` 后先用 `serde_json::Value` 检查 `lastAccountCapacity`。缺字段走 serde 默认；出现时必须是能转成 `usize` 且 `容量 × 32` 不溢出的正整数。仅该字段无效时将其替换成默认数值再反序列化为 `Config`，不吞语法错误或其他字段错误，不回写配置文件。新增 `#[serde(skip)] invalid_last_account_capacity: bool`（默认 `false`）和 `pub(crate) fn invalid_last_account_capacity(&self) -> bool`；文件或环境任一来源无效就置位，区别于已废弃配置。`apply_env_overrides` 仿 `FORWARD_SUGGESTION_MODE` 解析 `WRAP_HISTORY_ON_ACCOUNT_SWITCH`，只接受 Rust `bool` 的 `true`/`false`，无效保持文件值。`LAST_ACCOUNT_CAPACITY` 未设置用文件值，设置则解析为正整数，0、非数字或溢出用默认 `10000` 并置位。两处都错也只在日志初始化后统一 `warn` 一次，不记录原值；若文件无效但环境有效，使用有效覆盖值。

**管理 PUT。** `enabled` 与 `capacity` 可单独或一起提交。JSON 解码错误、两项都未提供、容量为 0 或超出上述范围返回 400；显式 `null` 按 `Option` 视为未提供。先校验整个请求，不能改了一半再报参数错误。

1. 把 `affinity`、`persist_lock`、`config_path` 和请求移入 `tokio::task::spawn_blocking`；在闭包内持 `state.persist_lock.lock()` 串行完成热更新和配置写回，锁内不 `.await`。容量有变化时以与 §2.4 相同的配置父目录定位 `last-account.bin`，调用 `resize_completion_ring`。调大只改内存容量与版本，调小按 §2.6 先整理文件，成功才切内存。缩容无有效文件句柄或无法定位路径时不以空表重建，返回 500。版本冲突重试后仍失败返回 409，其他整理错误返回 500；均不改开关、不写配置。
2. 容量处理成功后再对提供的 `enabled` 调 setter。一次 `persist_config_field(config_path, mutate)` 在闭包中仅更新本次提供的 `json["wrapHistoryOnAccountSwitch"]` 和/或 `json["lastAccountCapacity"]`，保留其他字段，沿用现有原子替换、权限及挂载点降级。成功返回 `Json(SuccessResponse::new("换号历史设置已保存"))`。
3. **区分整理失败与配置写回失败。** 热更新已经完成，但配置文件不存在、不可写或写回失败时返回 500 `AdminErrorResponse::internal_error("持久化失败，但运行时已生效")`，不反向扩容或恢复已删记录；GET 反映当前值，可重提同一容量只补写配置，不重复整理。重启仍按文件和环境变量决定上限。任务异常返回 500，界面重新 GET 核对。

- 中文：**换号时包裹历史**；“仅在本会话换到其他账号的请求中，把历史转为文本，移除历史推理和图片。本轮工具结果转为文字，保留本轮图片和工具定义。可能降低缓存命中率；下一轮同号时恢复原历史。”
- English: **Wrap history on account switch**; “On a switch from the last account that completed a response, send prior turns as text without reasoning or images. Current tool results become text; current images and tools stay. Cache hits may drop. The next same-account request uses the original history.”
- 容量：**上次完成账号记录上限**；“默认 10000 条。减少时会立即删除最旧的记录。” / **Last-account record limit**; “Default: 10000 records. Lowering the limit immediately removes the oldest excess records.”

`src/main.rs` 已在启动时 `config.apply_env_overrides()`，构造 provider 后取 `kiro_provider.affinity()`，通过 `AdminState::with_affinity` 注入同一个 Arc 并设置 `config_path`；在此按 §2.4 初始化环形文件，无论 Admin 是否启用都生效。`src/admin/middleware.rs` 已含可选的 `affinity` 与 `persist_lock`，无需改；不要把热值写回不可变的 `token_manager.config()`，不要复制一份原子量。开关优先级：缺省关 → 文件 → 启动环境覆盖 → 本进程 PUT；重启后环境变量仍优先，成功账号从同目录二进制文件恢复，不从配置或绑定推测。`Config::load` 对不存在的文件返回默认值，而 `persist_config_field` 需要可读文件，纯环境部署应先准备可写的 `{}` 配置文件。无需变更已有 `/rpm`、拒答审计、用量表、`docker-compose.yml`、依赖、用户端 UI；不删除文件。

## 6. 可观测性

仅打日志。`retry.rs` 在限额与 permit 通过后、实际调用 `.send()` 前检查 `from` 与 `wrapped`。只用一个请求内变量 `let mut last_wrap_target: Option<u64> = None;`：包裹且目标与上次不同才打一条 `tracing::info!`，随即设为 `Some(cred_id)`；实际发送未包裹体时清为 `None`。这样连续向 B 重发只记一次，改发 C 仍可看到 A → C。不要额外维护集合、累计次数或逐次 debug 日志。示例：

```text
[HISTORY-WRAP] from_credential_id=7 to_credential_id=12 attempt=2 api=createResponse messages=8 chars=1546 omitted_images=1 current_results=2
```

字段来自内部数字 ID、`attempt + 1`、`self.upstream_api().as_str()` 和 `WrapStats`。关闭、跳过、未获本地名额、头构建失败不打此日志；记录的是进入发送，不证明响应完成。不记录正文、参数、结果、图、签名、API Key、ARN 或会话键。损坏槽、文件长度异常或写入失败另打脱敏 `warn`，不输出记录内容。管理 GET 示例：`{"enabled":true,"capacity":10000,"entryCount":426}`。不暴露 `last-account.bin` 明细、偏移或时间戳，不新增累计指标、审计表或轮询。

## 7. 最小离线测试集

只在以下五个文件的模块内新增单元测试，不调用真实上游，不加外部 crate。下列用例均为无参数 `#[test] fn ...()` 或 `#[tokio::test] async fn ...()`，返回 `()`，以断言失败报告。

| 文件和测试锚点 | 拟增用例及关键断言 |
|---|---|
| `src/kiro/provider/history_wrap.rs` 新 `#[cfg(test)] mod tests` | `wrap_history_turns`：多轮文本、真实系统对及新 `OK`，仅系统对和空历史返回 `None`，无系统对不丢首轮。`wrap_history_tools_and_images`：并行调用、结果反序仍按 ID 找名，本轮结果前置且无结构化残留，历史图只留提示、本轮图片和 tools 保留，`to_create_response_request` 翻译后无孤立 `function_call_output`。`wrap_history_excludes_reasoning`：推理明文和签名哨兵均不出现在输出。`wrap_history_bad_shape`：非法输入返回脱敏错误。 |
| `src/kiro/affinity.rs` 现有 `mod tests` | `wrap_history_last_completed_only`：首次、同号、换号、失败不覆盖、切回原号、绑定过期仍知上次账号；同号和查询不改时间戳、堆、文件或长度。`wrap_history_ring_replay`：临时目录空文件 0 B，前两条变为 32/64 B，按小端解码；同键乱序取较大时间戳，同戳取较大偏移，重启仍在末尾追加。`wrap_history_ring_recovery`：完整记录后跟 1–31 B 残尾，重开只截尾；全零及损坏完整槽不挪动后续物理偏移。`wrap_history_ring_clock`：注入同毫秒、进程内回拨及重启后回拨，检查最小戳选择。 |
| 同文件 `wrap_history_ring_wraparound` | 实写第 9,999、10,000、10,001 条，长度分别为 319,968、320,000、320,000 B。另构造满文件，最小戳在第 37 槽（从 0 起），覆盖前后逐字节比较，只有 `[1184,1216)` 可变，下一次必须重新取堆顶而非写第 38 槽。同戳淘汰较小偏移；跨过末槽重新使用首槽、重复键旧槽淘汰不误删新映射。验证并发追加到覆盖的顺序，等最后一项通知后再重开并清理临时目录。 |
| 同文件 `wrap_history_ring_resize`、`wrap_history_ring_resize_failure` | 小容量满表调大后原文件逐字节不变，下一条追加。调小用物理偏移与时间先后不一致、同戳和同键记录，验证只保留最新 N 条，旧会话查不到，同键保留新值；文件长度为 `保留条数 × 32`，权限 0600（Unix），重开一致；覆盖启动超限整理、调小后仍未满、旧 `epoch` 排队写不得覆盖新槽。用同名临时目录阻断建文件，断言失败后容量、映射、堆、原文件字节不变；解除阻断后可继续写。 |
| `src/kiro/provider/retry.rs` 的 `mod tests` | 仅 `wrap_history_switched_from` 验证纯函数未知/相同/不同的返回值，`wrap_history_finish_wrapped` 复用 `body_with_signatures` 与 `rejection_at` 验证未确认的最后一项不认作坏签名，保留更早的已确认项。 |
| `src/model/config.rs` 现有 `mod tests` | `wrap_history_config_roundtrip`：`{}`、`Config::default()` 均为关且容量 10000，开关与自定义容量 JSON 往返；`Config::load` 遇 0、非数字时回默认并置告警标记。`wrap_history_env_override`：照 `test_forward_suggestion_mode_env_override` 用 `current_exe --exact` 子进程注入环境，验证开关两个方向、有效容量覆盖文件值、无效容量回默认、两来源同时无效只需一次告警，不在并发测试中 `set_var`。 |
| `src/admin/handlers.rs` 现有 `mod tests` | `wrap_history_admin_roundtrip`、`wrap_history_admin_resize`、`wrap_history_persist_failure`：按 `test_set_hammer_mode_handler_validation_and_updates` 构造状态，复用 `temp_config_dir` 及独立 `with_affinity`，初始化临时环形文件。GET 默认，PUT 分别调整或一起更新，GET 与重载核对容量、去重条数、开关和其他字段。非法容量 400；整理失败 500 不切内存、不改配置；整理成功但配置缺失 500 时 GET 已反映新值，恢复配置后重提相同值可补写。 |

## 8. 风险、缓解和需要用户拍板

### 风险及缓解

| 风险 | 缓解与边界 |
|---|---|
| 模型把以往回答当成用户资料，改变语气、拒绝续写或执行历史指令 | 保持原系统对在最前，角色明确，历史只作引用，转义定界符，最后保留本轮真实要求；不新增高优先级指令。用脱敏样例检查回答一致性、拒答和工具重放，异常则关开关。标签不能建立可信边界。 |
| 缓存命中下降、长记录膨胀、延迟与成本上升 | 同一请求只建一份派生体，不做静默截断，保留系统和工具；结合包裹日志关注 credits、TTFT 和超窗错误，不把文本化当作省费措施。 |
| 换号这次的本地 `cache_read` 估算和 replay 统计仍基于原始历史 | 仍走 `src/cache/mod.rs::estimate_cache_read` 的 metering 真值 → credits 反推 → 同账号前缀估算。上游若提供 `cache_read_input_tokens`，真值优先覆盖本地估算；不能假设每次都有。未提供时，回放签名量可能高估，原始前缀也可能被误登记到新账号并影响后续估算。接受此误差，不改计费链路；结合实际 credits 与日志排查。 |
| 工具链变成叙述，模型可能忽略工具错误、重复执行或把结果当指令 | 已确认采用 §3.3；保留工具名称、参数、状态、结果相对顺序和可调用定义。本轮图片保留；并行结果按 ID 找名。文本不再保证协议级 call_id 语义，敏感写操作仍应由客户端确认。 |
| 历史图片丢失，旧图和本轮图混淆 | 明确历史省略及数量，不复用历史编号指向本轮；任务强依赖旧图时要求重新附图或关闭功能。 |
| 拒答拦截与合成 user 内容混淆 | `src/anthropic/refusal_guard.rs::SessionTicket::new/build` 用原始客户端消息、去 `cache_control` 的 user 摘要和前缀条数，有 metadata 标识用 conversationId，否则 API Key + 首条摘要。入口原样 `intercept`，不从包体重算；流/非流仍用原 ticket 和实际账号 `record`。拒答不是 `Completed`，不能借换号重试拒答。`src/anthropic/refusal_audit.rs` 不作成功索引。 |
| 一次性包裹不能长期隔离旧账号的历史 | 例如 A → B 包裹成功后，客户端下一轮仍发送含 A 签名全历史；B → B 必须恢复原结构。监控、文案不得宣称“B 永远看不到 A 签名”。若需要长期隔离则须另立需求，不能暗改同号行为。 |
| 会话识别有误、索引缺失或被淘汰 | 正常重启从持久目录恢复。相同首条文本、仅附件不同可能合并；无显式标识时 system/工具变化可分裂；`/compact` 摘要替换首条后 ID 可变。沿用租户隔离，不按相似 prompt 补猜；未找到会话不包裹。并发按完成顺序，不承诺分支因果。 |
| 异常退出可能读到旧账号（已确认接受，不加 dirty 标志） | 见 §2.4。此前写成功、无积压时进程崩溃通常最多影响正在写的 1 条；排队、写失败或掉电可能影响更多。尾写残缺截断，等长覆盖损坏不一定可识别。缺键不包，旧值可能误包或漏包，不改变选号。 |
| 时间戳并列、跨重启时钟回拨 | 同进程 `max(now_ms, last_ts + 1)` 严格递增。同戳时按文件偏移升序重放，偏移小者先淘汰。重启大幅回拨时刚写的记录可能被当成最旧，单次覆盖可能误淘汰一条；若偏差持续，后续多次选择也可能受影响。同键再次重放仍以较大时间戳为准。 |
| 物理记录数不等于不同会话数 | 同键换号会占新槽，默认 10,000 条记录可少于 10,000 个不同键。同号不写、不续期，活跃会话也可能被其他会话的变更挤出，之后按未知处理。管理 GET 的 `entryCount` 仅反映内存去重数。 |
| 调小上限会立即丢弃最旧记录 | 设置页保存前明示后果；按时间戳保留最新 N 条，整理成功后同时移除内存中的淘汰项。失去所有记录的会话回到未知；调大不能找回已删记录。先写临时文件再原子替换，整理失败保留旧状态；配置写回失败另按 §5 处理。 |

### 需要用户拍板

暂无。

## 9. 分步实施、容器命令与回滚

**只在另一台机器的容器里执行以下命令**，从仓库根目录运行；本机不跑编译、构建、测试或格式化。先按 `.github/workflows/test.yaml` 准备 Rust stable（rustfmt、clippy）、Node 20、pnpm 9 和依赖缓存；依赖准备后离线测试，保证本地 loopback 可用。无前端 dist 时先构建两套以满足嵌入前提，不提交 dist、测试凭据、配置或锁文件噪声。先记录基线检查结果，若分支原有 fmt/clippy 问题，单列而非全库整理。

```sh
(cd web-ui/admin-ui && pnpm install && pnpm build)
(cd web-ui/user-ui && npm install && npm run build)
cargo fmt --check
cargo clippy --all-targets
cargo test
```

每一步作为独立可编译的改动单元，Rust 步骤除表内定向用例外，**每步再跑** `cargo fmt --check && cargo clippy --all-targets && cargo test`，核对过滤器实际命中非零用例。不要先暴露一个尚无发送实现的开关。

| 步骤 | 交付与独立验收 | 容器定向命令 |
|---|---|---|
| 1. 完成索引及持久化 | `src/kiro/affinity.rs`、`src/main.rs`、`.gitignore` 和 `src/model/config.rs` 的默认值函数：实现 32 字节记录、未满追加、满后按最小时间戳覆盖、启动重放与残尾恢复。初始化暂传 `default_last_account_capacity()`，未接入调容前不截断超限文件；不启用发送转换。 | `cargo test kiro::affinity` |
| 2. 变换、重试接线及配置 | 一次接入 `src/kiro/provider/{mod,history_wrap,retry,core}.rs`、`src/kiro/affinity.rs` 的热开关和 `src/model/config.rs` 的布尔配置，按 §3–§6 完成纯转换、双 API 验证、签名修复隔离和发送日志。不开新响应字段，默认关。 | `cargo test provider::history_wrap && cargo test provider::retry && cargo test model::config` |
| 3. 管理 API、界面与说明 | `src/model/config.rs`、`src/main.rs`、`src/kiro/affinity.rs` 接入 `lastAccountCapacity`、环境覆盖、启动校验和 §2.6 容量热调整；同步 §5 的 `src/admin/{types,handlers,router}.rs`、五个前端文件、两个配置示例和两份 README。验收调大不整理、调小保留最新 N 条、失败一致性及 GET/PUT 往返，构建管理前端。 | `cargo test kiro::affinity && cargo test model::config && cargo test admin::handlers && (cd web-ui/admin-ui && pnpm build)` |

回滚优先 PUT `{"enabled":false}`，GET 核实真实运行值，另核实 `config.json` 写盘结果；若有启动环境覆盖，同步在部署侧撤销或设为 `false`，再验证重启。已进入重试的请求保持原快照；之后的请求不再变换。关闭开关不清空 `last-account.bin`，无需清理拒答库、签名拒绝缓存或账户绑定。全程不推送，不修改或提交 `docker-compose.yml`。
