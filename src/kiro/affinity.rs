//! 会话亲和：同一会话尽量路由到同一账号，命中上游 prompt cache。
//!
//! 实测（2026-11-01，`e2e/p0-identity.mjs`、`e2e/p0-ttl.mjs`）：上游 prompt cache 按
//! 「账号 + 内容前缀」寻址，与 conversationId 无关；TTL 5 分钟，命中即续期。因此：
//! - 绑定只是偏好：账号能不能用完全由选号决定（[`MultiTokenManager::acquire_for_request`]），
//!   偏好账号在候选集里才会被选中
//! - 绑定空闲 5 分钟即失效：上游缓存已过期，继续绑定只会妨碍负载均衡
//! - 没有绑定的会话（新会话、子代理）按前缀族找 5 分钟内处理过同一前缀的账号，
//!   命中其它会话已写入的系统提示 + 工具定义缓存。前缀族全局共享、不按租户隔离：
//!   它只影响选哪个账号，不暴露内容
//!
//! | 事件                                   | 绑定                         |
//! |----------------------------------------|------------------------------|
//! | 无有效绑定                             | 绑定到本次账号               |
//! | 选号落在绑定账号（`Preferred`）        | 续期                         |
//! | 绑定账号本次请求内被避让（`Spilled`）  | 保持，不续期                 |
//! | 绑定账号不在候选集（`Fresh`）          | 改绑到本次账号               |
//! | 绑定账号上游限流                       | 连续计数，满 3 次解绑        |
//! | 某账号完整产出响应                     | 绑定到该账号、限流计数清零   |
//!
//! 完整产出响应的账号接管绑定：它刚处理过整段前缀，缓存比原绑定账号更长、更新，回原账号
//! 只会多付一轮增量、且原账号缓存更早过期。避让后请求失败则绑定不变（失败的账号没有可用缓存）。
//!
//! 前缀族同样只在完整产出响应时更新为该账号，失败的请求不会把新会话引向没有缓存的账号。
//!
//! [`MultiTokenManager::acquire_for_request`]: crate::kiro::token_manager::MultiTokenManager::acquire_for_request

use std::cmp::Reverse;
use std::collections::{BinaryHeap, HashMap};
use std::io::{BufReader, Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use parking_lot::Mutex;

use crate::kiro::token_manager::Placement;

/// 上游 prompt cache 的 TTL（命中即续期）：绑定空闲超过它就没有缓存可命中
const BINDING_IDLE_TTL: Duration = Duration::from_secs(5 * 60);
/// 绑定账号上游连续限流多少次后解绑。单次 429 多为端点级瞬时限流，端点桶封禁与
/// rotation_bias 已能让本次请求避让；过早解绑会丢掉整段已缓存的上下文
pub(crate) const THROTTLE_UNBIND_THRESHOLD: u32 = 3;
/// 绑定表容量上限：超出时先清理过期绑定，仍超出再淘汰最久未用的
const MAX_BINDINGS: usize = 100_000;
/// 前缀族表容量上限（淘汰规则同绑定表）
const MAX_PREFIX_FAMILIES: usize = 10_000;

/// 一次请求的亲和键
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RouteKeys {
    /// 会话（conversationId）
    pub conversation: String,
    /// 前缀族：内容前缀相同、可共享上游缓存的请求共有的摘要（无可共享前缀时为 `None`）
    pub prefix_family: Option<String>,
}

struct Binding {
    account: u64,
    last_used: Instant,
    upstream_throttles: u32,
}

/// 前缀族最近一次被处理的账号
struct FamilyHint {
    account: u64,
    last_used: Instant,
}

/// 持久化完成记录文件名（v2，48B 定长槽，含截断边界与 CRC32）
pub(crate) const COMPLETION_FILE: &str = "last-account-v2.bin";
/// 完成记录在 `last-account-v2.bin` 中的定长字节数（u128 key + u64 account + u64 ts_ms + u32 wrap_count + u64 prefix_hash + u32 crc32）
pub(crate) const SLOT_BYTES: usize = 48;
/// 合法 Unix 毫秒时间戳上限（9999-12-31T23:59:59.999Z），用于拦截极端损坏值
const MAX_VALID_TS_MS: u64 = 253_402_300_799_999;

/// 换号截断边界：非系统历史元素数与对应前缀的稳定指纹
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct WrapBoundary {
    pub(crate) wrap_count: u32,
    pub(crate) prefix_hash: u64,
}

/// 会话上一次完整产出响应的账号与有效截断边界
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct CompletedState {
    pub(crate) account: u64,
    pub(crate) boundary: Option<WrapBoundary>,
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
struct Completion {
    key: u128,
    account: u64,
    ts_ms: u64,
    boundary: Option<WrapBoundary>,
}
struct CompletionRing {
    capacity: usize,
    epoch: u64,
    revision: u64,
    slots: Vec<Option<Completion>>,
    latest: HashMap<u128, usize>,
    oldest: BinaryHeap<Reverse<(u64, usize)>>,
    tail: Option<tokio::sync::oneshot::Receiver<()>>,
}

#[derive(Clone, Copy)]
enum SlotWrite {
    Append(usize),
    Overwrite(usize),
}

#[derive(Default)]
struct CompletionStore {
    ring: Mutex<CompletionRing>,
    last_ts: AtomicU64,
    disk: Arc<tokio::sync::Mutex<Option<std::fs::File>>>,
}

fn is_valid_uuid_v4(key: u128) -> bool {
    let uuid = uuid::Uuid::from_u128(key);
    uuid.get_version() == Some(uuid::Version::Random)
        && uuid.get_variant() == uuid::Variant::RFC4122
}

fn conversation_key(conversation: &str) -> Option<u128> {
    let uuid = uuid::Uuid::parse_str(conversation).ok()?;
    let key = uuid.as_u128();
    is_valid_uuid_v4(key).then_some(key)
}

fn unix_ms() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| u64::try_from(d.as_millis()).unwrap_or(u64::MAX))
        .unwrap_or(0)
}

fn checked_slot_offset(slot: usize) -> std::io::Result<u64> {
    let bytes = slot.checked_mul(SLOT_BYTES).ok_or_else(|| {
        std::io::Error::new(
            std::io::ErrorKind::InvalidInput,
            "slot byte offset overflow",
        )
    })?;
    u64::try_from(bytes).map_err(|_| {
        std::io::Error::new(std::io::ErrorKind::InvalidInput, "slot u64 offset overflow")
    })
}

impl Completion {
    fn encode(self) -> [u8; SLOT_BYTES] {
        let mut buf = [0u8; SLOT_BYTES];
        buf[0..16].copy_from_slice(&self.key.to_le_bytes());
        buf[16..24].copy_from_slice(&self.account.to_le_bytes());
        buf[24..32].copy_from_slice(&self.ts_ms.to_le_bytes());
        let (wrap_count, prefix_hash) = match self.boundary {
            Some(b) => {
                debug_assert!(
                    b.wrap_count > 0,
                    "WrapBoundary::wrap_count must be non-zero"
                );
                (b.wrap_count, b.prefix_hash)
            }
            None => (0, 0),
        };
        buf[32..36].copy_from_slice(&wrap_count.to_le_bytes());
        buf[36..44].copy_from_slice(&prefix_hash.to_le_bytes());
        let crc = crate::kiro::parser::crc::crc32(&buf[..44]);
        buf[44..48].copy_from_slice(&crc.to_le_bytes());
        buf
    }

    fn decode(bytes: &[u8; SLOT_BYTES]) -> Option<Self> {
        if *bytes == [0u8; SLOT_BYTES] {
            return None;
        }
        let stored_crc = u32::from_le_bytes(bytes[44..48].try_into().ok()?);
        let computed_crc = crate::kiro::parser::crc::crc32(&bytes[..44]);
        if stored_crc != computed_crc {
            return None;
        }
        let key = u128::from_le_bytes(bytes[0..16].try_into().ok()?);
        let account = u64::from_le_bytes(bytes[16..24].try_into().ok()?);
        let ts_ms = u64::from_le_bytes(bytes[24..32].try_into().ok()?);
        let wrap_count = u32::from_le_bytes(bytes[32..36].try_into().ok()?);
        let prefix_hash = u64::from_le_bytes(bytes[36..44].try_into().ok()?);
        if !is_valid_uuid_v4(key) || ts_ms == 0 || ts_ms > MAX_VALID_TS_MS {
            return None;
        }
        let boundary = if wrap_count == 0 {
            if prefix_hash != 0 {
                return None;
            }
            None
        } else {
            Some(WrapBoundary {
                wrap_count,
                prefix_hash,
            })
        };
        Some(Self {
            key,
            account,
            ts_ms,
            boundary,
        })
    }
}

impl CompletionRing {
    fn new(capacity: usize) -> Self {
        assert!(capacity > 0, "completion ring capacity must be non-zero");
        Self {
            capacity,
            epoch: 0,
            revision: 0,
            slots: Vec::new(),
            latest: HashMap::new(),
            oldest: BinaryHeap::new(),
            tail: None,
        }
    }

    fn count(&self) -> usize {
        self.slots.len()
    }

    fn get(&self, key: u128) -> Option<CompletedState> {
        let &slot = self.latest.get(&key)?;
        self.slots.get(slot)?.as_ref().map(|entry| CompletedState {
            account: entry.account,
            boundary: entry.boundary,
        })
    }

    fn place(&mut self, entry: Completion) -> SlotWrite {
        let (slot, op) = if self.count() < self.capacity {
            let i = self.count();
            self.slots.push(Some(entry));
            (i, SlotWrite::Append(i))
        } else {
            let Reverse((_, i)) = self
                .oldest
                .pop()
                .expect("non-empty completion ring must have oldest slot");
            if let Some(old) = self.slots[i].replace(entry)
                && self.latest.get(&old.key) == Some(&i)
            {
                self.latest.remove(&old.key);
            }
            (i, SlotWrite::Overwrite(i))
        };
        self.latest.insert(entry.key, slot);
        self.oldest.push(Reverse((entry.ts_ms, slot)));
        self.revision = self.revision.wrapping_add(1);
        op
    }

    fn load(file: &mut std::fs::File, capacity: usize) -> std::io::Result<Self> {
        let capacity = capacity.max(1);
        let len = file.metadata()?.len();
        let slot_bytes_u64 = SLOT_BYTES as u64;
        let count_u64 = len / slot_bytes_u64;
        let keep = count_u64.checked_mul(slot_bytes_u64).ok_or_else(|| {
            std::io::Error::new(std::io::ErrorKind::InvalidData, "file length overflow")
        })?;
        let count = usize::try_from(count_u64).map_err(|_| {
            std::io::Error::new(std::io::ErrorKind::InvalidData, "slot count overflow")
        })?;
        let _ = checked_slot_offset(count)?;

        if len != keep {
            tracing::warn!(
                actual_bytes = len,
                truncated_bytes = keep,
                "last-account-v2.bin 尾部存在残缺记录，已截断至完整槽边界"
            );
            file.set_len(keep)?;
        }

        file.seek(SeekFrom::Start(0))?;
        let mut slots = Vec::with_capacity(count);
        let mut invalid_slots = 0usize;
        {
            let mut reader = BufReader::new(&mut *file);
            let mut buf = [0u8; SLOT_BYTES];
            for _ in 0..count {
                reader.read_exact(&mut buf)?;
                match Completion::decode(&buf) {
                    Some(entry) => slots.push(Some(entry)),
                    None => {
                        invalid_slots += 1;
                        slots.push(None);
                    }
                }
            }
        }
        if invalid_slots > 0 {
            tracing::warn!(
                invalid_slots,
                total_slots = count,
                "last-account-v2.bin 存在无效或损坏的记录槽，已跳过并等待后续复用"
            );
        }

        let effective_capacity = capacity.max(count);
        let mut ring = Self {
            capacity: effective_capacity,
            epoch: 0,
            revision: 0,
            slots,
            latest: HashMap::new(),
            oldest: BinaryHeap::new(),
            tail: None,
        };
        ring.rebuild();
        Ok(ring)
    }

    fn rebuild(&mut self) {
        self.latest.clear();
        let mut valid: Vec<(u64, usize, u128)> = Vec::new();
        let mut heap_items: Vec<Reverse<(u64, usize)>> = Vec::with_capacity(self.slots.len());

        for (i, slot) in self.slots.iter().enumerate() {
            match slot {
                Some(entry) => {
                    valid.push((entry.ts_ms, i, entry.key));
                    heap_items.push(Reverse((entry.ts_ms, i)));
                }
                None => {
                    heap_items.push(Reverse((0, i)));
                }
            }
        }

        valid.sort_unstable_by_key(|&(ts_ms, i, _)| (ts_ms, i));
        for (_, i, key) in valid {
            self.latest.insert(key, i);
        }
        self.oldest = BinaryHeap::from(heap_items);
    }

    /// 从物理槽快照在锁外生成缩容/整理后的候选环形表：按 `(ts_ms, 原槽号)` 升序保留最新 `min(N, valid)` 条有效记录
    fn retained_from_slots(
        slots: &[Option<Completion>],
        capacity: usize,
        epoch: u64,
        revision: u64,
    ) -> Self {
        assert!(capacity > 0, "completion ring capacity must be non-zero");
        let mut valid: Vec<(u64, usize, Completion)> = slots
            .iter()
            .enumerate()
            .filter_map(|(i, slot)| slot.map(|entry| (entry.ts_ms, i, entry)))
            .collect();
        valid.sort_unstable_by_key(|&(ts_ms, i, _)| (ts_ms, i));
        let keep = valid.len().min(capacity);
        let start = valid.len() - keep;
        let slots: Vec<Option<Completion>> = valid[start..]
            .iter()
            .map(|&(_, _, entry)| Some(entry))
            .collect();
        let mut ring = Self {
            capacity,
            epoch,
            revision,
            slots,
            latest: HashMap::new(),
            oldest: BinaryHeap::new(),
            tail: None,
        };
        ring.rebuild();
        ring
    }
}

impl Default for CompletionRing {
    fn default() -> Self {
        Self::new(crate::model::config::default_last_account_capacity())
    }
}

fn open_ring(path: &Path) -> std::io::Result<std::fs::File> {
    if let Some(parent) = path.parent()
        && !parent.as_os_str().is_empty()
    {
        std::fs::create_dir_all(parent)?;
    }
    // 打开前先检查 symlink_metadata，绝不跟随符号链接或打开非普通文件
    let file = match std::fs::symlink_metadata(path) {
        Ok(lmeta) => {
            if lmeta.file_type().is_symlink() || !lmeta.file_type().is_file() {
                return Err(std::io::Error::new(
                    std::io::ErrorKind::InvalidInput,
                    "last-account-v2.bin must be a regular file",
                ));
            }
            #[cfg(unix)]
            {
                use std::os::unix::fs::MetadataExt;
                if lmeta.nlink() > 1 {
                    return Err(std::io::Error::new(
                        std::io::ErrorKind::InvalidInput,
                        "last-account-v2.bin must not have hard links",
                    ));
                }
            }
            let file = std::fs::OpenOptions::new()
                .read(true)
                .write(true)
                .open(path)?;
            let fmeta = file.metadata()?;
            if !fmeta.is_file() {
                return Err(std::io::Error::new(
                    std::io::ErrorKind::InvalidInput,
                    "last-account-v2.bin must be a regular file",
                ));
            }
            #[cfg(unix)]
            {
                use std::os::unix::fs::MetadataExt;
                if lmeta.dev() != fmeta.dev() || lmeta.ino() != fmeta.ino() {
                    return Err(std::io::Error::new(
                        std::io::ErrorKind::InvalidInput,
                        "last-account-v2.bin changed while opening",
                    ));
                }
                if fmeta.nlink() > 1 {
                    return Err(std::io::Error::new(
                        std::io::ErrorKind::InvalidInput,
                        "last-account-v2.bin must not have hard links",
                    ));
                }
            }
            file
        }
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
            let mut options = std::fs::OpenOptions::new();
            options.read(true).write(true).create_new(true);
            #[cfg(unix)]
            {
                use std::os::unix::fs::OpenOptionsExt;
                options.mode(0o600);
            }
            options.open(path)?
        }
        Err(err) => return Err(err),
    };
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = file.metadata()?.permissions().mode() & 0o777;
        if mode != 0o600 {
            file.set_permissions(std::fs::Permissions::from_mode(0o600))?;
        }
    }
    Ok(file)
}

fn temp_ring_path(path: &Path) -> PathBuf {
    let mut os = path.as_os_str().to_os_string();
    os.push(".tmp");
    PathBuf::from(os)
}

/// 在同目录创建 0600 临时文件并写入全部候选有效槽，返回可读写句柄
fn stage_ring(tmp: &Path, candidate: &CompletionRing) -> std::io::Result<std::fs::File> {
    // 清理本实例遗留的普通临时文件；若存在同名目录或符号链接则拒绝覆盖
    match std::fs::symlink_metadata(tmp) {
        Ok(meta) if meta.file_type().is_file() => {
            let _ = std::fs::remove_file(tmp);
        }
        Ok(_) => {
            return Err(std::io::Error::new(
                std::io::ErrorKind::AlreadyExists,
                "temp ring path is not a regular file",
            ));
        }
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {}
        Err(err) => return Err(err),
    }
    let mut options = std::fs::OpenOptions::new();
    options.read(true).write(true).create_new(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let mut file = options.open(tmp)?;
    let write_res = (|| -> std::io::Result<()> {
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = file.metadata()?.permissions().mode() & 0o777;
            if mode != 0o600 {
                file.set_permissions(std::fs::Permissions::from_mode(0o600))?;
            }
        }
        let byte_len = candidate
            .slots
            .len()
            .checked_mul(SLOT_BYTES)
            .ok_or_else(|| {
                std::io::Error::new(
                    std::io::ErrorKind::InvalidInput,
                    "staged ring size overflow",
                )
            })?;
        let mut buf = Vec::with_capacity(byte_len);
        for entry in candidate.slots.iter().flatten() {
            buf.extend_from_slice(&entry.encode());
        }
        file.write_all(&buf)?;
        file.flush()?;
        Ok(())
    })();
    if let Err(err) = write_res {
        drop(file);
        let _ = std::fs::remove_file(tmp);
        return Err(err);
    }
    Ok(file)
}

fn write_slot(
    file: &mut std::fs::File,
    op: SlotWrite,
    entry: Completion,
    capacity: usize,
) -> std::io::Result<()> {
    let max_bytes = checked_slot_offset(capacity)?;
    match op {
        SlotWrite::Append(i) => {
            if i >= capacity {
                return Err(std::io::Error::new(
                    std::io::ErrorKind::InvalidData,
                    "append slot index exceeds capacity",
                ));
            }
            let expected_offset = checked_slot_offset(i)?;
            let end = file.seek(SeekFrom::End(0))?;
            if end != expected_offset || end >= max_bytes {
                return Err(std::io::Error::new(
                    std::io::ErrorKind::InvalidData,
                    "file length does not match append slot offset",
                ));
            }
            file.write_all(&entry.encode())
        }
        SlotWrite::Overwrite(i) => {
            if i >= capacity {
                return Err(std::io::Error::new(
                    std::io::ErrorKind::InvalidData,
                    "overwrite slot index exceeds capacity",
                ));
            }
            let offset = checked_slot_offset(i)?;
            let len = file.metadata()?.len();
            if len < max_bytes || len % (SLOT_BYTES as u64) != 0 {
                return Err(std::io::Error::new(
                    std::io::ErrorKind::InvalidData,
                    "file length not ready for overwrite",
                ));
            }
            file.seek(SeekFrom::Start(offset))?;
            file.write_all(&entry.encode())
        }
    }
}

impl CompletionStore {
    fn next_timestamp(&self, now_ms: u64) -> u64 {
        let prev = self.last_ts.load(Ordering::Relaxed);
        let next = now_ms.max(prev.saturating_add(1));
        self.last_ts.store(next, Ordering::Relaxed);
        next
    }

    fn record(self: &Arc<Self>, key: u128, account: u64, boundary: Option<WrapBoundary>) {
        self.record_at(key, account, boundary, unix_ms());
    }

    fn record_at(
        self: &Arc<Self>,
        key: u128,
        account: u64,
        boundary: Option<WrapBoundary>,
        now_ms: u64,
    ) {
        let (op, entry, capacity, epoch, previous, done) = {
            let mut ring = self.ring.lock();
            if ring.get(key) == Some(CompletedState { account, boundary }) {
                return;
            }
            let ts_ms = self.next_timestamp(now_ms);
            let entry = Completion {
                key,
                account,
                ts_ms,
                boundary,
            };
            let op = ring.place(entry);
            let capacity = ring.capacity;
            let epoch = ring.epoch;
            let (done, rx) = tokio::sync::oneshot::channel();
            let previous = ring.tail.replace(rx);
            (op, entry, capacity, epoch, previous, done)
        };
        self.persist_slot(op, entry, capacity, epoch, previous, done);
    }
    fn persist_slot(
        self: &Arc<Self>,
        op: SlotWrite,
        entry: Completion,
        capacity: usize,
        epoch: u64,
        previous: Option<tokio::sync::oneshot::Receiver<()>>,
        done: tokio::sync::oneshot::Sender<()>,
    ) {
        let Ok(handle) = tokio::runtime::Handle::try_current() else {
            let _ = done.send(());
            return;
        };
        let store = Arc::clone(self);
        handle.spawn(async move {
            if let Some(prev) = previous {
                let _ = prev.await;
            }
            let mut disk_guard = Arc::clone(&store.disk).lock_owned().await;
            if disk_guard.is_none() {
                let _ = done.send(());
                return;
            }
            let store_for_io = Arc::clone(&store);
            let join_res = tokio::task::spawn_blocking(move || {
                let current_epoch = store_for_io.ring.lock().epoch;
                if current_epoch != epoch {
                    return;
                }
                let Some(file) = disk_guard.as_mut() else {
                    return;
                };
                if let Err(err) = write_slot(file, op, entry, capacity) {
                    tracing::warn!(
                        error = %err,
                        "写入 last-account-v2.bin 失败，已暂停当前进程的文件写入"
                    );
                    *disk_guard = None;
                }
            })
            .await;
            if let Err(err) = join_res {
                tracing::warn!(error = %err, "last-account-v2.bin 后台写入任务异常");
            }
            let _ = done.send(());
        });
    }

    /// 异步热调整容量：先 `.await` 取得文件锁，再把 owned guard 移入 `spawn_blocking` 完成整理与切换。
    /// 同容量无操作；调大不整理文件；调小在 `ring` 锁外排序与写 0600 临时文件，rename 成功后再切换内存与句柄。
    async fn resize(self: &Arc<Self>, path: PathBuf, capacity: usize) -> std::io::Result<()> {
        if !crate::model::config::is_valid_last_account_capacity(capacity) {
            return Err(std::io::Error::new(
                std::io::ErrorKind::InvalidInput,
                "invalid completion ring capacity",
            ));
        }
        let disk_guard = Arc::clone(&self.disk).lock_owned().await;
        let store = Arc::clone(self);
        tokio::task::spawn_blocking(move || {
            store.resize_with_disk_guard(disk_guard, &path, capacity)
        })
        .await
        .map_err(|err| std::io::Error::other(format!("resize task failed: {err}")))?
    }

    fn resize_with_disk_guard(
        &self,
        mut disk_guard: tokio::sync::OwnedMutexGuard<Option<std::fs::File>>,
        path: &Path,
        capacity: usize,
    ) -> std::io::Result<()> {
        {
            let mut ring = self.ring.lock();
            if capacity == ring.capacity {
                return Ok(());
            }
            if capacity > ring.capacity {
                ring.capacity = capacity;
                ring.revision = ring.revision.wrapping_add(1);
                return Ok(());
            }
        }
        if disk_guard.is_none() {
            return Err(std::io::Error::new(
                std::io::ErrorKind::NotConnected,
                "last-account-v2.bin file handle unavailable",
            ));
        }

        let tmp = temp_ring_path(path);
        for attempt in 0..2 {
            // 仅在短暂内存锁内克隆轻量快照，排序重建与临时文件落盘全部在锁外完成
            let (snapshot_rev, snapshot_epoch, slots_snapshot) = {
                let mut ring = self.ring.lock();
                if capacity == ring.capacity {
                    return Ok(());
                }
                if capacity > ring.capacity {
                    ring.capacity = capacity;
                    ring.revision = ring.revision.wrapping_add(1);
                    return Ok(());
                }
                (ring.revision, ring.epoch, ring.slots.clone())
            };

            let candidate = CompletionRing::retained_from_slots(
                &slots_snapshot,
                capacity,
                snapshot_epoch,
                snapshot_rev,
            );
            let staged_file = stage_ring(&tmp, &candidate)?;

            let mut ring = self.ring.lock();
            if ring.revision != snapshot_rev {
                drop(ring);
                drop(staged_file);
                let _ = std::fs::remove_file(&tmp);
                if attempt == 0 {
                    continue;
                }
                return Err(std::io::Error::new(
                    std::io::ErrorKind::WouldBlock,
                    "completion ring updated concurrently during resize",
                ));
            }

            if let Err(err) = std::fs::rename(&tmp, path) {
                drop(ring);
                drop(staged_file);
                let _ = std::fs::remove_file(&tmp);
                return Err(err);
            }

            // rename 成功后再做零分配状态切换：保留最新异步写链尾并推进 epoch，拦截旧偏移写
            let mut committed = candidate;
            committed.tail = ring.tail.take();
            committed.epoch = ring.epoch.wrapping_add(1);
            committed.revision = ring.revision.wrapping_add(1);
            *ring = committed;
            *disk_guard = Some(staged_file);
            return Ok(());
        }

        unreachable!("resize loop exits on every branch")
    }
}

fn is_live(last_used: Instant, now: Instant) -> bool {
    now.saturating_duration_since(last_used) < BINDING_IDLE_TTL
}

/// 累计计数（管理页展示）
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct AffinityMetrics {
    /// 选号落在会话绑定账号的次数
    pub preferred: u64,
    /// 有效绑定被改到其它账号的次数（首次绑定不计）
    pub rebinds: u64,
    /// 无绑定的会话按前缀族落到已缓存该前缀的账号的次数
    pub prefix_hits: u64,
}

/// 会话（conversationId）→ 账号的亲和绑定，以及前缀族 → 最近账号的提示
#[derive(Default)]
pub struct Affinity {
    bindings: Mutex<HashMap<String, Binding>>,
    families: Mutex<HashMap<String, FamilyHint>>,
    preferred: AtomicU64,
    rebinds: AtomicU64,
    prefix_hits: AtomicU64,
    completions: Arc<CompletionStore>,
    wrap_history_on_account_switch: AtomicBool,
}

impl Affinity {
    pub fn new() -> Self {
        Self::default()
    }

    /// 本次请求偏好的账号：会话的有效绑定，没有则取前缀族最近处理过的账号
    pub fn preferred(&self, keys: &RouteKeys) -> Option<u64> {
        self.preferred_at(keys, Instant::now())
    }

    /// 会话是否有有效绑定（没有的是新会话，选号时受 RPM 软上限约束）
    pub fn is_bound(&self, conversation: &str) -> bool {
        self.bound_account_at(conversation, Instant::now())
            .is_some()
    }

    /// 记录本次请求的选号结果（`placement` 相对于 [`Self::preferred`] 的返回值）
    pub fn on_routed(&self, keys: &RouteKeys, account: u64, placement: Placement) {
        self.on_routed_at(keys, account, placement, Instant::now());
    }

    /// 账号上游限流（HTTP 429 或流中途的限流帧）
    pub fn on_upstream_throttled(&self, conversation: &str, account: u64) {
        let mut bindings = self.bindings.lock();
        let Some(binding) = bindings
            .get_mut(conversation)
            .filter(|b| b.account == account)
        else {
            return;
        };
        binding.upstream_throttles += 1;
        if binding.upstream_throttles < THROTTLE_UNBIND_THRESHOLD {
            return;
        }
        bindings.remove(conversation);
        tracing::info!(
            conversation,
            account,
            "会话亲和解绑：绑定账号连续上游限流 {} 次",
            THROTTLE_UNBIND_THRESHOLD
        );
    }

    /// 账号完整产出了响应：它已写入本次整段前缀的缓存，接管会话绑定与前缀族
    pub(crate) fn on_completed(
        &self,
        keys: &RouteKeys,
        account: u64,
        boundary: Option<WrapBoundary>,
    ) {
        self.on_completed_at(keys, account, boundary, Instant::now());
    }

    pub fn metrics(&self) -> AffinityMetrics {
        AffinityMetrics {
            preferred: self.preferred.load(Ordering::Relaxed),
            rebinds: self.rebinds.load(Ordering::Relaxed),
            prefix_hits: self.prefix_hits.load(Ordering::Relaxed),
        }
    }

    /// 启动时打开并重放 `last-account-v2.bin`，加载完成索引
    pub(crate) async fn init_completion_ring(&self, path: PathBuf, capacity: usize) {
        let capacity = capacity.max(1);
        let store = Arc::clone(&self.completions);
        let mut disk_guard = Arc::clone(&store.disk).lock_owned().await;
        let store_for_io = Arc::clone(&store);
        let path_for_load = path.clone();
        let join_res = tokio::task::spawn_blocking(move || {
            if path_for_load
                .file_name()
                .is_some_and(|name| name == COMPLETION_FILE)
            {
                let legacy_path = path_for_load.with_file_name("last-account.bin");
                match std::fs::symlink_metadata(&legacy_path) {
                    Ok(_) => {
                        tracing::info!(
                            "检测到同目录存在 last-account.bin，旧版完成记录已忽略，未迁移"
                        );
                    }
                    Err(err) if err.kind() == std::io::ErrorKind::NotFound => {}
                    Err(err) => {
                        tracing::warn!(
                            error_kind = ?err.kind(),
                            "检查旧版完成记录文件状态失败，已忽略并继续加载 last-account-v2.bin"
                        );
                    }
                }
            }
            let mut file = match open_ring(&path_for_load) {
                Ok(file) => file,
                Err(err) => {
                    tracing::warn!(
                        error = %err,
                        "打开 last-account-v2.bin 失败，本进程将仅使用内存完成索引"
                    );
                    *store_for_io.ring.lock() = CompletionRing::new(capacity);
                    *disk_guard = None;
                    return None;
                }
            };
            let loaded = match CompletionRing::load(&mut file, capacity) {
                Ok(loaded) => loaded,
                Err(err) => {
                    tracing::warn!(
                        error = %err,
                        "读取 last-account-v2.bin 失败，保留原文件并仅使用内存完成索引"
                    );
                    *store_for_io.ring.lock() = CompletionRing::new(capacity);
                    *disk_guard = None;
                    return None;
                }
            };
            let count = loaded.count();
            let unique = loaded.latest.len();
            let effective_capacity = loaded.capacity;
            let needs_compact = count > capacity;
            *store_for_io.ring.lock() = loaded;
            *disk_guard = Some(file);
            Some((count, unique, effective_capacity, needs_compact))
        })
        .await;
        match join_res {
            Ok(Some((count, _unique, effective_capacity, true))) => {
                match store.resize(path, capacity).await {
                    Ok(()) => {
                        let (new_cap, new_unique, new_records) = {
                            let ring = store.ring.lock();
                            (ring.capacity, ring.latest.len(), ring.count())
                        };
                        tracing::info!(
                            previous_records = count,
                            records = new_records,
                            sessions = new_unique,
                            capacity = new_cap,
                            "已加载并整理超限的上次完成账号索引 last-account-v2.bin"
                        );
                    }
                    Err(err) => {
                        tracing::warn!(
                            error = %err,
                            configured_capacity = capacity,
                            effective_capacity,
                            "启动整理超限 last-account-v2.bin 失败，保留原文件并继续使用原有效容量"
                        );
                    }
                }
            }
            Ok(Some((count, unique, effective_capacity, false))) => {
                tracing::info!(
                    records = count,
                    sessions = unique,
                    capacity = effective_capacity,
                    "已加载上次完成账号索引 last-account-v2.bin"
                );
            }
            Ok(None) => {}
            Err(err) => {
                tracing::warn!(
                    error = %err,
                    "初始化 last-account-v2.bin 后台任务异常，本进程将仅使用内存完成索引"
                );
                *store.ring.lock() = CompletionRing::new(capacity);
                *store.disk.lock().await = None;
            }
        }
    }

    /// 查询会话上一次完整产出响应的账号与截断边界（不续期）
    pub(crate) fn last_completed(&self, conversation: &str) -> Option<CompletedState> {
        let key = conversation_key(conversation)?;
        self.completions.ring.lock().get(key)
    }

    /// 仅测试用：投影会话上一次完整产出响应的凭据 ID
    #[cfg(test)]
    pub(crate) fn last_completed_account(&self, conversation: &str) -> Option<u64> {
        self.last_completed(conversation).map(|s| s.account)
    }

    /// 返回当前完成索引的 `(capacity, 去重会话数)`
    pub(crate) fn completion_status(&self) -> (usize, usize) {
        let ring = self.completions.ring.lock();
        (ring.capacity, ring.latest.len())
    }

    /// 异步热调整完成索引容量（先 `.await` 取得文件锁，再在 `spawn_blocking` 中做磁盘整理）
    pub(crate) async fn resize_completion_ring(
        &self,
        path: PathBuf,
        capacity: usize,
    ) -> std::io::Result<()> {
        self.completions.resize(path, capacity).await
    }

    /// 换号时将历史转成文本的运行时开关
    pub(crate) fn wrap_history_on_account_switch(&self) -> bool {
        self.wrap_history_on_account_switch.load(Ordering::Relaxed)
    }

    /// 热更新换号时将历史转成文本的开关
    pub(crate) fn set_wrap_history_on_account_switch(&self, enabled: bool) {
        self.wrap_history_on_account_switch
            .store(enabled, Ordering::Relaxed);
    }

    fn preferred_at(&self, keys: &RouteKeys, now: Instant) -> Option<u64> {
        if let Some(account) = self.bound_account_at(&keys.conversation, now) {
            return Some(account);
        }
        let family = keys.prefix_family.as_deref()?;
        self.families
            .lock()
            .get(family)
            .filter(|hint| is_live(hint.last_used, now))
            .map(|hint| hint.account)
    }

    fn bound_account_at(&self, conversation: &str, now: Instant) -> Option<u64> {
        let mut bindings = self.bindings.lock();
        let binding = bindings.get(conversation)?;
        if is_live(binding.last_used, now) {
            return Some(binding.account);
        }
        bindings.remove(conversation);
        None
    }

    fn on_routed_at(&self, keys: &RouteKeys, account: u64, placement: Placement, now: Instant) {
        self.route_conversation(&keys.conversation, account, placement, now);
    }

    fn route_conversation(
        &self,
        conversation: &str,
        account: u64,
        placement: Placement,
        now: Instant,
    ) {
        let mut bindings = self.bindings.lock();
        let live = bindings
            .get_mut(conversation)
            .filter(|b| is_live(b.last_used, now));

        let Some(binding) = live else {
            // 没有有效绑定时，偏好只可能来自前缀族
            if placement == Placement::Preferred {
                self.prefix_hits.fetch_add(1, Ordering::Relaxed);
            }
            bindings.insert(
                conversation.to_string(),
                Binding {
                    account,
                    last_used: now,
                    upstream_throttles: 0,
                },
            );
            enforce_capacity(&mut bindings, MAX_BINDINGS, now, |b| b.last_used);
            return;
        };

        match placement {
            Placement::Preferred => {
                if binding.account == account {
                    binding.last_used = now;
                }
                self.preferred.fetch_add(1, Ordering::Relaxed);
            }
            Placement::Spilled => {}
            Placement::Fresh => {
                if binding.account != account {
                    self.rebinds.fetch_add(1, Ordering::Relaxed);
                }
                *binding = Binding {
                    account,
                    last_used: now,
                    upstream_throttles: 0,
                };
            }
        }
    }

    fn on_completed_at(
        &self,
        keys: &RouteKeys,
        account: u64,
        boundary: Option<WrapBoundary>,
        now: Instant,
    ) {
        if let Some(key) = conversation_key(&keys.conversation) {
            self.completions.record(key, account, boundary);
        }
        self.complete_conversation(&keys.conversation, account, now);

        let Some(family) = &keys.prefix_family else {
            return;
        };
        let mut families = self.families.lock();
        families.insert(
            family.clone(),
            FamilyHint {
                account,
                last_used: now,
            },
        );
        enforce_capacity(&mut families, MAX_PREFIX_FAMILIES, now, |h| h.last_used);
    }

    fn complete_conversation(&self, conversation: &str, account: u64, now: Instant) {
        let mut bindings = self.bindings.lock();
        let taken_over = bindings
            .get(conversation)
            .is_some_and(|b| is_live(b.last_used, now) && b.account != account);
        if taken_over {
            self.rebinds.fetch_add(1, Ordering::Relaxed);
        }
        bindings.insert(
            conversation.to_string(),
            Binding {
                account,
                last_used: now,
                upstream_throttles: 0,
            },
        );
        enforce_capacity(&mut bindings, MAX_BINDINGS, now, |b| b.last_used);
    }
}

fn enforce_capacity<V>(
    map: &mut HashMap<String, V>,
    max: usize,
    now: Instant,
    last_used: impl Fn(&V) -> Instant,
) {
    if map.len() <= max {
        return;
    }
    map.retain(|_, v| is_live(last_used(v), now));
    while map.len() > max {
        let Some(oldest) = map
            .iter()
            .min_by_key(|(_, v)| last_used(v))
            .map(|(k, _)| k.clone())
        else {
            break;
        };
        map.remove(&oldest);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const KEY: &str = "conversation-1";
    const FAMILY: &str = "family-1";

    fn keys(conversation: &str, family: Option<&str>) -> RouteKeys {
        RouteKeys {
            conversation: conversation.to_string(),
            prefix_family: family.map(str::to_string),
        }
    }

    fn session() -> RouteKeys {
        keys(KEY, None)
    }

    #[test]
    fn test_fresh_binds_and_preferred_returns_account() {
        let affinity = Affinity::new();
        assert_eq!(affinity.preferred(&session()), None);

        affinity.on_routed(&session(), 7, Placement::Fresh);
        assert_eq!(affinity.preferred(&session()), Some(7));
        assert_eq!(
            affinity.metrics(),
            AffinityMetrics::default(),
            "首次绑定不计改绑"
        );
    }

    #[test]
    fn test_binding_expires_after_idle_ttl_and_use_refreshes_it() {
        let affinity = Affinity::new();
        let t0 = Instant::now();
        affinity.on_routed_at(&session(), 7, Placement::Fresh, t0);

        let t4 = t0 + Duration::from_secs(4 * 60);
        assert_eq!(affinity.preferred_at(&session(), t4), Some(7));
        affinity.on_routed_at(&session(), 7, Placement::Preferred, t4);
        // 距首次绑定 8 分钟，但距上次使用 4 分钟：仍有效
        assert_eq!(
            affinity.preferred_at(&session(), t4 + Duration::from_secs(4 * 60)),
            Some(7)
        );
        assert_eq!(
            affinity.preferred_at(&session(), t4 + BINDING_IDLE_TTL),
            None
        );
    }

    #[test]
    fn test_spilled_keeps_binding_without_refresh() {
        let affinity = Affinity::new();
        let t0 = Instant::now();
        affinity.on_routed_at(&session(), 7, Placement::Fresh, t0);
        affinity.on_routed_at(
            &session(),
            8,
            Placement::Spilled,
            t0 + Duration::from_secs(60),
        );

        assert_eq!(
            affinity.preferred_at(&session(), t0 + Duration::from_secs(61)),
            Some(7)
        );
        assert_eq!(
            affinity.preferred_at(&session(), t0 + BINDING_IDLE_TTL),
            None
        );
    }

    #[test]
    fn test_fresh_on_other_account_counts_rebind() {
        let affinity = Affinity::new();
        affinity.on_routed(&session(), 7, Placement::Fresh);
        affinity.on_routed(&session(), 8, Placement::Fresh);

        assert_eq!(affinity.preferred(&session()), Some(8));
        assert_eq!(affinity.metrics().rebinds, 1);
    }

    #[test]
    fn test_consecutive_upstream_throttles_unbind() {
        let affinity = Affinity::new();
        affinity.on_routed(&session(), 7, Placement::Fresh);
        for _ in 1..THROTTLE_UNBIND_THRESHOLD {
            affinity.on_upstream_throttled(KEY, 7);
        }
        assert_eq!(affinity.preferred(&session()), Some(7));

        affinity.on_upstream_throttled(KEY, 7);
        assert_eq!(affinity.preferred(&session()), None);
    }

    #[test]
    fn test_completed_resets_throttle_streak() {
        let affinity = Affinity::new();
        affinity.on_routed(&session(), 7, Placement::Fresh);
        for _ in 1..THROTTLE_UNBIND_THRESHOLD {
            affinity.on_upstream_throttled(KEY, 7);
        }
        affinity.on_completed(&session(), 7, None);
        for _ in 1..THROTTLE_UNBIND_THRESHOLD {
            affinity.on_upstream_throttled(KEY, 7);
        }
        assert_eq!(affinity.preferred(&session()), Some(7));
    }

    #[test]
    fn test_completion_on_other_account_takes_over_binding() {
        // 绑定账号被避让，溢出到 8 并完整产出：8 已缓存整段前缀，绑定改到 8
        let affinity = Affinity::new();
        affinity.on_routed(&session(), 7, Placement::Fresh);
        affinity.on_routed(&session(), 8, Placement::Spilled);
        assert_eq!(affinity.preferred(&session()), Some(7), "完成前不动绑定");

        affinity.on_completed(&session(), 8, None);
        assert_eq!(affinity.preferred(&session()), Some(8));
        assert_eq!(affinity.metrics().rebinds, 1);

        // 原绑定账号的限流报告不再影响绑定
        for _ in 0..THROTTLE_UNBIND_THRESHOLD {
            affinity.on_upstream_throttled(KEY, 7);
        }
        assert_eq!(affinity.preferred(&session()), Some(8));
    }

    #[test]
    fn test_completion_after_binding_expired_binds_without_rebind() {
        let affinity = Affinity::new();
        let t0 = Instant::now();
        affinity.on_routed_at(&session(), 7, Placement::Fresh, t0);

        let later = t0 + BINDING_IDLE_TTL;
        affinity.on_completed_at(&session(), 8, None, later);
        assert_eq!(affinity.preferred_at(&session(), later), Some(8));
        assert_eq!(affinity.metrics().rebinds, 0, "过期绑定被替换不算改绑");
    }

    #[test]
    fn test_unbound_session_prefers_family_account() {
        let affinity = Affinity::new();
        affinity.on_completed(&keys("a", Some(FAMILY)), 7, None);

        let new_session = keys("b", Some(FAMILY));
        assert_eq!(affinity.preferred(&new_session), Some(7));
        affinity.on_routed(&new_session, 7, Placement::Preferred);

        assert_eq!(affinity.preferred(&keys("b", None)), Some(7), "已绑定");
        let metrics = affinity.metrics();
        assert_eq!(metrics.prefix_hits, 1);
        assert_eq!(metrics.preferred, 0, "前缀族命中不计入绑定命中");
    }

    #[test]
    fn test_family_hint_only_follows_completed_requests() {
        // 路由到账号但请求失败：该账号没有可用缓存，前缀族不应指向它
        let affinity = Affinity::new();
        affinity.on_completed(&keys("a", Some(FAMILY)), 7, None);
        affinity.on_routed(&keys("b", Some(FAMILY)), 8, Placement::Fresh);

        assert_eq!(affinity.preferred(&keys("c", Some(FAMILY))), Some(7));
    }

    #[test]
    fn test_binding_outranks_family() {
        let affinity = Affinity::new();
        affinity.on_completed(&keys("a", Some(FAMILY)), 7, None);
        affinity.on_completed(&keys("b", Some(FAMILY)), 8, None);

        // 前缀族最近落在 8，但 a 自身绑定 7
        assert_eq!(affinity.preferred(&keys("a", Some(FAMILY))), Some(7));
        assert_eq!(affinity.preferred(&keys("c", Some(FAMILY))), Some(8));
    }

    #[test]
    fn test_family_hint_expires_with_cache_ttl() {
        let affinity = Affinity::new();
        let t0 = Instant::now();
        affinity.on_completed_at(&keys("a", Some(FAMILY)), 7, None, t0);

        let new_session = keys("b", Some(FAMILY));
        assert_eq!(
            affinity.preferred_at(&new_session, t0 + Duration::from_secs(4 * 60)),
            Some(7)
        );
        assert_eq!(
            affinity.preferred_at(&new_session, t0 + BINDING_IDLE_TTL),
            None
        );
    }

    #[test]
    fn test_unbound_session_landing_elsewhere_binds_without_hit() {
        // 前缀族账号不可用（不在候选集 / 被避让）：会话绑到实际账号，完成后前缀族改指向它
        let affinity = Affinity::new();
        affinity.on_completed(&keys("a", Some(FAMILY)), 7, None);

        let new_session = keys("b", Some(FAMILY));
        affinity.on_routed(&new_session, 8, Placement::Spilled);
        affinity.on_completed(&new_session, 8, None);

        assert_eq!(affinity.preferred(&new_session), Some(8));
        assert_eq!(affinity.preferred(&keys("c", Some(FAMILY))), Some(8));
        let metrics = affinity.metrics();
        assert_eq!(metrics.prefix_hits, 0);
        assert_eq!(metrics.rebinds, 0);
    }

    #[test]
    fn test_capacity_evicts_least_recently_used() {
        let affinity = Affinity::new();
        let t0 = Instant::now();
        for i in 0..=MAX_BINDINGS {
            let at = t0 + Duration::from_micros(i as u64);
            affinity.on_routed_at(&keys(&format!("k{i}"), None), 1, Placement::Fresh, at);
        }
        let bindings = affinity.bindings.lock();
        assert_eq!(bindings.len(), MAX_BINDINGS);
        assert!(!bindings.contains_key("k0"), "最久未用的绑定应被淘汰");
    }

    struct TestDir(PathBuf);

    impl TestDir {
        fn new(label: &str) -> Self {
            let path = std::env::temp_dir()
                .join(format!("kiro-affinity-{label}-{}", uuid::Uuid::new_v4()));
            std::fs::create_dir_all(&path).unwrap();
            Self(path)
        }

        fn file(&self, name: &str) -> PathBuf {
            self.0.join(name)
        }
    }

    impl Drop for TestDir {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.0);
        }
    }

    fn new_conv_id() -> (String, u128) {
        let u = uuid::Uuid::new_v4();
        (u.to_string(), u.as_u128())
    }

    async fn flush_writes(affinity: &Affinity) {
        let rx = affinity.completions.ring.lock().tail.take();
        if let Some(rx) = rx {
            let _ = rx.await;
        }
    }

    fn recompute_slot_crc(slot: &mut [u8; SLOT_BYTES]) {
        let crc = crate::kiro::parser::crc::crc32(&slot[..44]);
        slot[44..48].copy_from_slice(&crc.to_le_bytes());
    }

    #[tokio::test]
    async fn wrap_history_last_completed_only() {
        let dir = TestDir::new("last-completed");
        let path = dir.file(COMPLETION_FILE);
        let affinity = Affinity::new();
        assert!(!affinity.wrap_history_on_account_switch());
        affinity.set_wrap_history_on_account_switch(true);
        assert!(affinity.wrap_history_on_account_switch());
        affinity.set_wrap_history_on_account_switch(false);
        assert!(!affinity.wrap_history_on_account_switch());

        affinity.init_completion_ring(path.clone(), 16).await;
        assert_eq!(affinity.completion_status(), (16, 0));
        assert_eq!(std::fs::metadata(&path).unwrap().len(), 0);

        let (conv, _key) = new_conv_id();
        let rk = keys(&conv, None);
        assert_eq!(affinity.last_completed(&conv), None);
        assert_eq!(affinity.last_completed_account(&conv), None);
        assert_eq!(affinity.last_completed("not-a-uuid"), None);

        // 路由和限流不写完成索引
        let t0 = Instant::now();
        affinity.on_routed_at(&rk, 7, Placement::Fresh, t0);
        affinity.on_routed_at(&rk, 8, Placement::Spilled, t0);
        affinity.on_upstream_throttled(&conv, 7);
        assert_eq!(affinity.last_completed(&conv), None);
        assert_eq!(std::fs::metadata(&path).unwrap().len(), 0);

        // 首次完成（prefix_family = None 也应记录）
        affinity.on_completed_at(&rk, 7, None, t0);
        flush_writes(&affinity).await;
        assert_eq!(
            affinity.last_completed(&conv),
            Some(CompletedState {
                account: 7,
                boundary: None,
            })
        );
        assert_eq!(affinity.last_completed_account(&conv), Some(7));
        assert_eq!(affinity.completion_status(), (16, 1));
        assert_eq!(std::fs::metadata(&path).unwrap().len(), SLOT_BYTES as u64);

        let bytes_after_first = std::fs::read(&path).unwrap();
        let (ts_before, rev_before, oldest_before, slots_before) = {
            let ring = affinity.completions.ring.lock();
            (
                affinity.completions.last_ts.load(Ordering::Relaxed),
                ring.revision,
                ring.oldest.peek().copied(),
                ring.slots.clone(),
            )
        };

        // 查询和同号同边界再次完成：不改时间戳、堆、版本、文件或长度，但仍刷新绑定与前缀族
        assert_eq!(affinity.last_completed_account(&conv), Some(7));
        let rk_family = keys(&conv, Some(FAMILY));
        affinity.on_completed_at(&rk_family, 7, None, t0 + Duration::from_secs(10));
        flush_writes(&affinity).await;
        {
            let ring = affinity.completions.ring.lock();
            assert_eq!(
                affinity.completions.last_ts.load(Ordering::Relaxed),
                ts_before
            );
            assert_eq!(ring.revision, rev_before);
            assert_eq!(ring.oldest.peek().copied(), oldest_before);
            assert_eq!(ring.slots, slots_before);
        }
        assert_eq!(std::fs::read(&path).unwrap(), bytes_after_first);
        assert_eq!(std::fs::metadata(&path).unwrap().len(), SLOT_BYTES as u64);
        assert_eq!(
            affinity.preferred_at(&keys("other", Some(FAMILY)), t0 + Duration::from_secs(11)),
            Some(7),
            "完成记录无变化时仍须更新前缀族"
        );

        // 换号带边界完成：写入新槽，去重会话数仍为 1
        let b1 = WrapBoundary {
            wrap_count: 2,
            prefix_hash: 0x1122_3344_5566_7788,
        };
        affinity.on_completed_at(&rk, 8, Some(b1), t0 + Duration::from_secs(20));
        flush_writes(&affinity).await;
        assert_eq!(
            affinity.last_completed(&conv),
            Some(CompletedState {
                account: 8,
                boundary: Some(b1),
            })
        );
        assert_eq!(affinity.completion_status(), (16, 1));
        assert_eq!(
            std::fs::metadata(&path).unwrap().len(),
            (2 * SLOT_BYTES) as u64
        );

        // 同号同边界（carry）：零写入
        let bytes_after_b1 = std::fs::read(&path).unwrap();
        let (ts_b1, rev_b1, oldest_b1, slots_b1) = {
            let ring = affinity.completions.ring.lock();
            (
                affinity.completions.last_ts.load(Ordering::Relaxed),
                ring.revision,
                ring.oldest.peek().copied(),
                ring.slots.clone(),
            )
        };
        affinity.on_completed_at(&rk, 8, Some(b1), t0 + Duration::from_secs(22));
        flush_writes(&affinity).await;
        {
            let ring = affinity.completions.ring.lock();
            assert_eq!(affinity.completions.last_ts.load(Ordering::Relaxed), ts_b1);
            assert_eq!(ring.revision, rev_b1);
            assert_eq!(ring.oldest.peek().copied(), oldest_b1);
            assert_eq!(ring.slots, slots_b1);
        }
        assert_eq!(std::fs::read(&path).unwrap(), bytes_after_b1);

        // 同号、同 N、不同 H（重锚）：属于状态变化，必须写新槽
        let b1_reanchor = WrapBoundary {
            wrap_count: 2,
            prefix_hash: 0xAABB_CCDD_EEFF_0011,
        };
        affinity.on_completed_at(&rk, 8, Some(b1_reanchor), t0 + Duration::from_secs(24));
        flush_writes(&affinity).await;
        assert_eq!(
            affinity.last_completed(&conv),
            Some(CompletedState {
                account: 8,
                boundary: Some(b1_reanchor),
            })
        );
        assert_eq!(
            std::fs::metadata(&path).unwrap().len(),
            (3 * SLOT_BYTES) as u64
        );

        // 同号清除边界（例如关闭开关或空历史完成后）：属于状态变化，写新槽
        affinity.on_completed_at(&rk, 8, None, t0 + Duration::from_secs(26));
        flush_writes(&affinity).await;
        assert_eq!(
            affinity.last_completed(&conv),
            Some(CompletedState {
                account: 8,
                boundary: None,
            })
        );
        assert_eq!(
            std::fs::metadata(&path).unwrap().len(),
            (4 * SLOT_BYTES) as u64
        );

        // 失败/限流解绑不覆盖完成索引
        for _ in 0..THROTTLE_UNBIND_THRESHOLD {
            affinity.on_upstream_throttled(&conv, 8);
        }
        assert_eq!(
            affinity.preferred_at(&rk, t0 + Duration::from_secs(27)),
            None
        );
        assert_eq!(affinity.last_completed_account(&conv), Some(8));

        // 切回原号完成，且验证非零 N 下 prefix_hash = 0 合法
        let b_zero_hash = WrapBoundary {
            wrap_count: 6,
            prefix_hash: 0,
        };
        affinity.on_completed_at(&rk, 7, Some(b_zero_hash), t0 + Duration::from_secs(30));
        flush_writes(&affinity).await;
        assert_eq!(
            affinity.last_completed(&conv),
            Some(CompletedState {
                account: 7,
                boundary: Some(b_zero_hash),
            })
        );
        assert_eq!(
            std::fs::metadata(&path).unwrap().len(),
            (5 * SLOT_BYTES) as u64
        );

        // 绑定空闲过期后仍知上次完成账号与边界
        let expired = t0 + Duration::from_secs(30) + BINDING_IDLE_TTL;
        assert_eq!(affinity.preferred_at(&rk, expired), None);
        assert_eq!(
            affinity.last_completed(&conv),
            Some(CompletedState {
                account: 7,
                boundary: Some(b_zero_hash),
            })
        );

        // 账号 ID 为 0 仍可区分于未知
        let (conv_zero, _) = new_conv_id();
        affinity.on_completed_at(&keys(&conv_zero, None), 0, None, expired);
        flush_writes(&affinity).await;
        assert_eq!(
            affinity.last_completed(&conv_zero),
            Some(CompletedState {
                account: 0,
                boundary: None,
            })
        );
        assert_eq!(affinity.completion_status(), (16, 2));
    }

    #[tokio::test]
    async fn wrap_history_ring_replay() {
        let dir = TestDir::new("ring-replay");
        let path = dir.file(COMPLETION_FILE);
        let affinity = Affinity::new();
        affinity.init_completion_ring(path.clone(), 16).await;
        assert_eq!(std::fs::metadata(&path).unwrap().len(), 0);
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&path).unwrap().permissions().mode() & 0o777;
            assert_eq!(mode, 0o600);
        }

        // 前两条写入分别变为 48 / 96 B，逐字段验证小端布局与 CRC32
        let (conv1, key1) = new_conv_id();
        affinity.on_completed(&keys(&conv1, None), 42, None);
        flush_writes(&affinity).await;
        let raw1 = std::fs::read(&path).unwrap();
        assert_eq!(raw1.len(), SLOT_BYTES);
        assert_eq!(u128::from_le_bytes(raw1[0..16].try_into().unwrap()), key1);
        assert_eq!(u64::from_le_bytes(raw1[16..24].try_into().unwrap()), 42);
        assert!(u64::from_le_bytes(raw1[24..32].try_into().unwrap()) > 0);
        assert_eq!(u32::from_le_bytes(raw1[32..36].try_into().unwrap()), 0);
        assert_eq!(u64::from_le_bytes(raw1[36..44].try_into().unwrap()), 0);
        assert_eq!(
            u32::from_le_bytes(raw1[44..48].try_into().unwrap()),
            crate::kiro::parser::crc::crc32(&raw1[..44])
        );

        let (conv2, key2) = new_conv_id();
        let boundary2 = WrapBoundary {
            wrap_count: 6,
            prefix_hash: 0x0102_0304_0506_0708,
        };
        affinity.on_completed(&keys(&conv2, None), 99, Some(boundary2));
        flush_writes(&affinity).await;
        let raw2 = std::fs::read(&path).unwrap();
        assert_eq!(raw2.len(), 2 * SLOT_BYTES);
        let slot1 = &raw2[SLOT_BYTES..2 * SLOT_BYTES];
        assert_eq!(u128::from_le_bytes(slot1[0..16].try_into().unwrap()), key2);
        assert_eq!(u64::from_le_bytes(slot1[16..24].try_into().unwrap()), 99);
        assert!(u64::from_le_bytes(slot1[24..32].try_into().unwrap()) > 0);
        assert_eq!(u32::from_le_bytes(slot1[32..36].try_into().unwrap()), 6);
        assert_eq!(
            u64::from_le_bytes(slot1[36..44].try_into().unwrap()),
            0x0102_0304_0506_0708
        );
        assert_eq!(
            u32::from_le_bytes(slot1[44..48].try_into().unwrap()),
            crate::kiro::parser::crc::crc32(&slot1[..44])
        );

        // 手工构造同键乱序与同戳并列记录，验证重放按整条状态选取，绝不拼装不同槽的账号与边界
        let replay_path = dir.file("replay.bin");
        let (conv_a, key_a) = new_conv_id();
        let (conv_b, key_b) = new_conv_id();
        let b_a_new = WrapBoundary {
            wrap_count: 4,
            prefix_hash: 0xDEAD_BEEF_0000_0001,
        };
        let b_a_old = WrapBoundary {
            wrap_count: 2,
            prefix_hash: 0xDEAD_BEEF_0000_0002,
        };
        let b_b_tie_win = WrapBoundary {
            wrap_count: 8,
            prefix_hash: 0,
        };
        let mut data = Vec::new();
        // 同键乱序：大时间戳在前，小时间戳在后 -> 取大时间戳整条状态（account 10, b_a_new）
        data.extend_from_slice(
            &Completion {
                key: key_a,
                account: 10,
                ts_ms: 500,
                boundary: Some(b_a_new),
            }
            .encode(),
        );
        data.extend_from_slice(
            &Completion {
                key: key_a,
                account: 20,
                ts_ms: 300,
                boundary: Some(b_a_old),
            }
            .encode(),
        );
        // 同时间戳：偏移大的在后 -> 取较大偏移整条状态（account 40, b_b_tie_win，含合法 0 哈希）
        data.extend_from_slice(
            &Completion {
                key: key_b,
                account: 30,
                ts_ms: 400,
                boundary: None,
            }
            .encode(),
        );
        data.extend_from_slice(
            &Completion {
                key: key_b,
                account: 40,
                ts_ms: 400,
                boundary: Some(b_b_tie_win),
            }
            .encode(),
        );
        std::fs::write(&replay_path, &data).unwrap();

        let reopened = Affinity::new();
        reopened.init_completion_ring(replay_path.clone(), 16).await;
        assert_eq!(
            reopened.last_completed(&conv_a),
            Some(CompletedState {
                account: 10,
                boundary: Some(b_a_new),
            })
        );
        assert_eq!(
            reopened.last_completed(&conv_b),
            Some(CompletedState {
                account: 40,
                boundary: Some(b_b_tie_win),
            })
        );
        assert_eq!(reopened.completion_status(), (16, 2));

        // 重启后未满仍在末尾追加
        let (conv_c, key_c) = new_conv_id();
        let b_c = WrapBoundary {
            wrap_count: 10,
            prefix_hash: 0xFACE_FEED,
        };
        reopened.on_completed(&keys(&conv_c, None), 77, Some(b_c));
        flush_writes(&reopened).await;
        let after = std::fs::read(&replay_path).unwrap();
        assert_eq!(after.len(), 5 * SLOT_BYTES);
        assert_eq!(&after[..4 * SLOT_BYTES], data.as_slice());
        let tail = Completion::decode(after[4 * SLOT_BYTES..].try_into().unwrap()).unwrap();
        assert_eq!(tail.key, key_c);
        assert_eq!(tail.account, 77);
        assert_eq!(tail.boundary, Some(b_c));
    }

    #[tokio::test]
    async fn wrap_history_ring_recovery() {
        let dir = TestDir::new("ring-recovery");
        let (conv_a, key_a) = new_conv_id();
        let (conv_b, key_b) = new_conv_id();
        let b_a = WrapBoundary {
            wrap_count: 2,
            prefix_hash: 0x1111_2222_3333_4444,
        };
        let b_b = WrapBoundary {
            wrap_count: 4,
            prefix_hash: 0,
        };
        let valid_a = Completion {
            key: key_a,
            account: 11,
            ts_ms: 100,
            boundary: Some(b_a),
        }
        .encode();
        let valid_b = Completion {
            key: key_b,
            account: 22,
            ts_ms: 200,
            boundary: Some(b_b),
        }
        .encode();

        // 完整记录后跟 1..=47 B 残尾，重开只截尾
        for tail_len in 1..SLOT_BYTES {
            let path = dir.file(&format!("tail-{tail_len}.bin"));
            let mut raw = Vec::with_capacity(2 * SLOT_BYTES + tail_len);
            raw.extend_from_slice(&valid_a);
            raw.extend_from_slice(&valid_b);
            raw.extend(std::iter::repeat_n(0xABu8, tail_len));
            std::fs::write(&path, &raw).unwrap();

            let affinity = Affinity::new();
            affinity.init_completion_ring(path.clone(), 8).await;
            assert_eq!(
                std::fs::metadata(&path).unwrap().len(),
                (2 * SLOT_BYTES) as u64
            );
            assert_eq!(
                affinity.last_completed(&conv_a),
                Some(CompletedState {
                    account: 11,
                    boundary: Some(b_a),
                })
            );
            assert_eq!(
                affinity.last_completed(&conv_b),
                Some(CompletedState {
                    account: 22,
                    boundary: Some(b_b),
                })
            );
        }

        // 全零及各类损坏完整槽（含重算 CRC 的非法字段与 CRC 翻转）不挪动后续物理偏移，且满表后优先复用
        let corrupt_path = dir.file("corrupt.bin");
        let mut raw = Vec::new();
        raw.extend_from_slice(&valid_a); // slot 0
        raw.extend_from_slice(&[0u8; SLOT_BYTES]); // slot 1: 全零
        // slot 2: 非法 UUID v4（version = 1，重算 CRC 以单独覆盖 UUID 校验）
        let mut bad_uuid = valid_a;
        let v1_key = uuid::Uuid::parse_str("6ba7b810-9dad-11d1-80b4-00c04fd430c8")
            .unwrap()
            .as_u128();
        bad_uuid[0..16].copy_from_slice(&v1_key.to_le_bytes());
        recompute_slot_crc(&mut bad_uuid);
        raw.extend_from_slice(&bad_uuid);
        // slot 3: 时间戳为 0（重算 CRC）
        let mut zero_ts = valid_a;
        zero_ts[24..32].copy_from_slice(&0u64.to_le_bytes());
        recompute_slot_crc(&mut zero_ts);
        raw.extend_from_slice(&zero_ts);
        // slot 4: 极端非法时间戳（重算 CRC）
        let mut extreme_ts = valid_a;
        extreme_ts[24..32].copy_from_slice(&u64::MAX.to_le_bytes());
        recompute_slot_crc(&mut extreme_ts);
        raw.extend_from_slice(&extreme_ts);
        // slot 5: N=0 但 H!=0（重算 CRC，必须整槽作废，不得降级为有效账号加 None）
        let (_, key_bad_boundary) = new_conv_id();
        let mut zero_n_nonzero_h = Completion {
            key: key_bad_boundary,
            account: 33,
            ts_ms: 300,
            boundary: None,
        }
        .encode();
        zero_n_nonzero_h[36..44].copy_from_slice(&0x1234u64.to_le_bytes());
        recompute_slot_crc(&mut zero_n_nonzero_h);
        raw.extend_from_slice(&zero_n_nonzero_h);
        // slot 6: CRC 位翻转
        let mut bad_crc = valid_a;
        bad_crc[44] ^= 0x01;
        raw.extend_from_slice(&bad_crc);
        // slot 7: 载荷位翻转但沿用旧 CRC
        let mut flipped_payload = valid_b;
        flipped_payload[36] ^= 0x80;
        raw.extend_from_slice(&flipped_payload);
        raw.extend_from_slice(&valid_b); // slot 8
        std::fs::write(&corrupt_path, &raw).unwrap();

        let affinity = Affinity::new();
        affinity.init_completion_ring(corrupt_path.clone(), 9).await;
        {
            let ring = affinity.completions.ring.lock();
            assert_eq!(ring.count(), 9);
            assert!(ring.slots[0].is_some());
            for idx in 1..=7 {
                assert!(ring.slots[idx].is_none(), "损坏槽 {idx} 应被跳过");
            }
            assert!(ring.slots[8].is_some());
        }
        assert_eq!(
            affinity.last_completed(&conv_a),
            Some(CompletedState {
                account: 11,
                boundary: Some(b_a),
            })
        );
        assert_eq!(
            affinity.last_completed(&conv_b),
            Some(CompletedState {
                account: 22,
                boundary: Some(b_b),
            })
        );
        assert_eq!(affinity.completion_status(), (9, 2));

        // 后续 7 次写入应优先复用损坏槽 1..=7，不动槽 0 和槽 8
        for acc in 100..107u64 {
            let (c, _) = new_conv_id();
            affinity.on_completed(&keys(&c, None), acc, None);
        }
        flush_writes(&affinity).await;
        let after = std::fs::read(&corrupt_path).unwrap();
        assert_eq!(after.len(), 9 * SLOT_BYTES);
        assert_eq!(&after[0..SLOT_BYTES], &valid_a);
        assert_eq!(&after[8 * SLOT_BYTES..9 * SLOT_BYTES], &valid_b);
        assert_eq!(affinity.last_completed_account(&conv_a), Some(11));
        assert_eq!(affinity.last_completed_account(&conv_b), Some(22));
        assert_eq!(affinity.completion_status(), (9, 9));
    }

    #[tokio::test]
    async fn wrap_history_ring_clock() {
        let dir = TestDir::new("ring-clock");
        let path = dir.file(COMPLETION_FILE);
        let affinity = Affinity::new();
        affinity.init_completion_ring(path.clone(), 4).await;

        let (c1, k1) = new_conv_id();
        let (c2, k2) = new_conv_id();
        let (c3, k3) = new_conv_id();
        let (c4, k4) = new_conv_id();
        let (c5, k5) = new_conv_id();

        // 同毫秒注入 -> 严格递增 1000, 1001, 1002
        affinity.completions.record_at(k1, 1, None, 1000);
        affinity.completions.record_at(k2, 2, None, 1000);
        affinity.completions.record_at(k3, 3, None, 1000);
        // 进程内时钟回拨 -> 仍严格递增为 1003
        affinity.completions.record_at(k4, 4, None, 500);
        {
            let ring = affinity.completions.ring.lock();
            let ts: Vec<u64> = ring.slots.iter().map(|s| s.unwrap().ts_ms).collect();
            assert_eq!(ts, vec![1000, 1001, 1002, 1003]);
        }

        // 满表后进程内回拨仍淘汰最旧槽 0（ts=1000），新记录时间戳为 1004
        affinity.completions.record_at(k5, 5, None, 400);
        flush_writes(&affinity).await;
        assert_eq!(affinity.last_completed_account(&c1), None);
        assert_eq!(affinity.last_completed_account(&c5), Some(5));
        {
            let ring = affinity.completions.ring.lock();
            assert_eq!(ring.slots[0].unwrap().ts_ms, 1004);
            assert_eq!(ring.slots[0].unwrap().key, k5);
        }

        // 重启后时钟大幅回拨：槽内现有 ts = [1004, 1001, 1002, 1003]
        let restarted = Affinity::new();
        restarted.init_completion_ring(path.clone(), 4).await;
        let (c6, k6) = new_conv_id();
        let (c7, k7) = new_conv_id();
        // 首次回拨写淘汰最小戳槽 1（ts=1001），写入 ts=500
        restarted.completions.record_at(k6, 6, None, 500);
        assert_eq!(restarted.last_completed_account(&c2), None);
        assert_eq!(restarted.last_completed_account(&c6), Some(6));
        // 再次写入时槽 1（ts=500）成为全表最小戳而被选中覆盖
        restarted.completions.record_at(k7, 7, None, 501);
        flush_writes(&restarted).await;
        assert_eq!(restarted.last_completed_account(&c6), None);
        assert_eq!(restarted.last_completed_account(&c7), Some(7));
        assert_eq!(restarted.last_completed_account(&c3), Some(3));
        assert_eq!(restarted.last_completed_account(&c4), Some(4));
        assert_eq!(restarted.last_completed_account(&c5), Some(5));
    }

    #[tokio::test]
    async fn wrap_history_ring_wraparound() {
        let dir = TestDir::new("ring-wraparound");

        // 1. 实写第 9,999、10,000、10,001 条，核对 48B 文件长度（479,952 / 480,000 / 480,000 B）
        let default_path = dir.file("default-10k.bin");
        let affinity = Affinity::new();
        let default_cap = crate::model::config::default_last_account_capacity();
        assert_eq!(default_cap, 10_000);
        affinity
            .init_completion_ring(default_path.clone(), default_cap)
            .await;

        let (first_conv, _) = new_conv_id();
        affinity.on_completed(&keys(&first_conv, None), 1, None);
        for i in 1..9_999u64 {
            let (c, _) = new_conv_id();
            affinity.on_completed(&keys(&c, None), i + 1, None);
        }
        flush_writes(&affinity).await;
        assert_eq!(std::fs::metadata(&default_path).unwrap().len(), 479_952);

        let (conv_10000, _) = new_conv_id();
        let b_10000 = WrapBoundary {
            wrap_count: 2,
            prefix_hash: 10_000,
        };
        affinity.on_completed(&keys(&conv_10000, None), 10_000, Some(b_10000));
        flush_writes(&affinity).await;
        assert_eq!(std::fs::metadata(&default_path).unwrap().len(), 480_000);
        assert_eq!(affinity.last_completed_account(&first_conv), Some(1));

        let (conv_10001, _) = new_conv_id();
        let b_10001 = WrapBoundary {
            wrap_count: 4,
            prefix_hash: 10_001,
        };
        affinity.on_completed(&keys(&conv_10001, None), 10_001, Some(b_10001));
        flush_writes(&affinity).await;
        assert_eq!(std::fs::metadata(&default_path).unwrap().len(), 480_000);
        assert_eq!(affinity.last_completed(&first_conv), None);
        assert_eq!(
            affinity.last_completed(&conv_10000),
            Some(CompletedState {
                account: 10_000,
                boundary: Some(b_10000),
            })
        );
        assert_eq!(
            affinity.last_completed(&conv_10001),
            Some(CompletedState {
                account: 10_001,
                boundary: Some(b_10001),
            })
        );

        // 2. 满文件最小戳在第 37 槽，仅 [1776, 1824) 可变；下一次重新取堆顶槽 12（[576, 624)）而非第 38 槽（[1824, 1872)）
        let slot37_path = dir.file("slot37.bin");
        let total_slots = 64usize;
        let mut initial_bytes = Vec::with_capacity(total_slots * SLOT_BYTES);
        for i in 0..total_slots {
            let (_, k) = new_conv_id();
            let ts_ms = match i {
                37 => 100, // 最小戳
                12 => 200, // 次小戳（不是 38 槽）
                38 => 5000,
                _ => 1000 + i as u64,
            };
            initial_bytes.extend_from_slice(
                &Completion {
                    key: k,
                    account: i as u64,
                    ts_ms,
                    boundary: None,
                }
                .encode(),
            );
        }
        std::fs::write(&slot37_path, &initial_bytes).unwrap();

        let aff37 = Affinity::new();
        aff37
            .init_completion_ring(slot37_path.clone(), total_slots)
            .await;
        let before = std::fs::read(&slot37_path).unwrap();
        let (_, k_new1) = new_conv_id();
        aff37.completions.record_at(k_new1, 777, None, 9000);
        flush_writes(&aff37).await;
        let after1 = std::fs::read(&slot37_path).unwrap();
        assert_eq!(after1.len(), before.len());
        let slot37_start = 37 * SLOT_BYTES;
        let slot37_end = 38 * SLOT_BYTES;
        assert_eq!((slot37_start, slot37_end), (1776, 1824));
        assert_eq!(&before[..slot37_start], &after1[..slot37_start]);
        assert_eq!(&before[slot37_end..], &after1[slot37_end..]);
        assert_ne!(
            &before[slot37_start..slot37_end],
            &after1[slot37_start..slot37_end]
        );

        // 下一次必须重写堆顶槽 12（[576, 624)），而不是第 38 槽（[1824, 1872)）
        let (_, k_new2) = new_conv_id();
        aff37.completions.record_at(k_new2, 888, None, 9001);
        flush_writes(&aff37).await;
        let after2 = std::fs::read(&slot37_path).unwrap();
        let slot38_start = 38 * SLOT_BYTES;
        let slot38_end = 39 * SLOT_BYTES;
        assert_eq!((slot38_start, slot38_end), (1824, 1872));
        assert_eq!(
            &after1[slot38_start..slot38_end],
            &after2[slot38_start..slot38_end]
        );
        let slot12_start = 12 * SLOT_BYTES;
        let slot12_end = 13 * SLOT_BYTES;
        assert_eq!((slot12_start, slot12_end), (576, 624));
        assert_eq!(&after1[..slot12_start], &after2[..slot12_start]);
        assert_eq!(&after1[slot12_end..], &after2[slot12_end..]);
        assert_ne!(
            &after1[slot12_start..slot12_end],
            &after2[slot12_start..slot12_end]
        );

        // 3. 同戳淘汰较小偏移
        let tie_path = dir.file("tie.bin");
        let (c_t0, k_t0) = new_conv_id();
        let (c_t1, k_t1) = new_conv_id();
        let (c_t2, k_t2) = new_conv_id();
        let (c_t3, k_t3) = new_conv_id();
        let mut tie_raw = Vec::new();
        for (k, acc, ts) in [
            (k_t0, 0, 500),
            (k_t1, 1, 100),
            (k_t2, 2, 500),
            (k_t3, 3, 100),
        ] {
            tie_raw.extend_from_slice(
                &Completion {
                    key: k,
                    account: acc,
                    ts_ms: ts,
                    boundary: Some(WrapBoundary {
                        wrap_count: acc as u32 + 1,
                        prefix_hash: ts,
                    }),
                }
                .encode(),
            );
        }
        std::fs::write(&tie_path, &tie_raw).unwrap();
        let aff_tie = Affinity::new();
        aff_tie.init_completion_ring(tie_path.clone(), 4).await;
        let (_, k_t4) = new_conv_id();
        aff_tie.completions.record_at(k_t4, 4, None, 600);
        flush_writes(&aff_tie).await;
        assert_eq!(
            aff_tie.last_completed_account(&c_t1),
            None,
            "同戳应先淘汰较小偏移槽 1"
        );
        assert_eq!(aff_tie.last_completed_account(&c_t3), Some(3));
        assert_eq!(aff_tie.last_completed_account(&c_t0), Some(0));
        assert_eq!(aff_tie.last_completed_account(&c_t2), Some(2));

        // 4. 跨过末槽重新使用首槽 + 重复键旧槽淘汰不误删新映射（含边界变化）
        let dup_path = dir.file("dup-wrap.bin");
        let aff_dup = Affinity::new();
        aff_dup.init_completion_ring(dup_path.clone(), 3).await;
        let (c_dup, k_dup) = new_conv_id();
        let (c_mid, k_mid) = new_conv_id();
        let (c_last, k_last) = new_conv_id();
        let b_dup_old = WrapBoundary {
            wrap_count: 2,
            prefix_hash: 0xAA,
        };
        let b_dup_new = WrapBoundary {
            wrap_count: 2,
            prefix_hash: 0xBB,
        };
        aff_dup.completions.record_at(k_dup, 1, Some(b_dup_old), 10); // slot 0
        aff_dup.completions.record_at(k_mid, 2, None, 20); // slot 1
        aff_dup
            .completions
            .record_at(k_dup, 99, Some(b_dup_new), 30); // slot 2（同键新值）
        assert_eq!(
            aff_dup.last_completed(&c_dup),
            Some(CompletedState {
                account: 99,
                boundary: Some(b_dup_new),
            })
        );
        // 跨过末槽 2 后复用首槽 0（旧 c_dup），不得误删槽 2 的最新映射
        aff_dup.completions.record_at(k_last, 3, None, 40); // overwrite slot 0
        flush_writes(&aff_dup).await;
        assert_eq!(
            aff_dup.last_completed(&c_dup),
            Some(CompletedState {
                account: 99,
                boundary: Some(b_dup_new),
            })
        );
        assert_eq!(aff_dup.last_completed_account(&c_mid), Some(2));
        assert_eq!(aff_dup.last_completed_account(&c_last), Some(3));
        assert_eq!(
            aff_dup.completions.ring.lock().slots[0].unwrap().key,
            k_last
        );

        // 5. 并发追加到覆盖的顺序一致性：等待最后通知后重开核对完整状态（含边界）
        let conc_path = dir.file("concurrent.bin");
        let aff_conc = Arc::new(Affinity::new());
        aff_conc.init_completion_ring(conc_path.clone(), 8).await;
        let mut convs = Vec::with_capacity(24);
        let mut handles = Vec::with_capacity(24);
        for i in 0..24u64 {
            let (c, _) = new_conv_id();
            convs.push(c.clone());
            let aff = Arc::clone(&aff_conc);
            handles.push(tokio::spawn(async move {
                let boundary = (i % 2 == 0).then_some(WrapBoundary {
                    wrap_count: (i as u32) + 1,
                    prefix_hash: i.wrapping_mul(0x9E37_79B9_7F4A_7C15),
                });
                aff.on_completed(&keys(&c, None), i + 1, boundary);
            }));
        }
        for h in handles {
            h.await.unwrap();
        }
        flush_writes(&aff_conc).await;
        assert_eq!(
            std::fs::metadata(&conc_path).unwrap().len(),
            (8 * SLOT_BYTES) as u64
        );

        let expected: Vec<(String, Option<CompletedState>)> = convs
            .iter()
            .map(|c| (c.clone(), aff_conc.last_completed(c)))
            .collect();
        assert_eq!(expected.iter().filter(|(_, v)| v.is_some()).count(), 8);

        let reopened = Affinity::new();
        reopened.init_completion_ring(conc_path.clone(), 8).await;
        for (c, want) in expected {
            assert_eq!(reopened.last_completed(&c), want);
        }
    }

    #[tokio::test]
    async fn wrap_history_ring_resize() {
        let dir = TestDir::new("ring-resize");
        let path = dir.file(COMPLETION_FILE);
        let affinity = Arc::new(Affinity::new());
        affinity.init_completion_ring(path.clone(), 4).await;

        // 1. 小容量满表调大：原文件逐字节不变，下一条追加到末尾
        let (c1, k1) = new_conv_id();
        let (c2, k2) = new_conv_id();
        let (c3, k3) = new_conv_id();
        let (c4, k4) = new_conv_id();
        let b2 = WrapBoundary {
            wrap_count: 2,
            prefix_hash: 0x2002,
        };
        let b4 = WrapBoundary {
            wrap_count: 4,
            prefix_hash: 0,
        };
        affinity.completions.record_at(k1, 1, None, 100);
        affinity.completions.record_at(k2, 2, Some(b2), 200);
        affinity.completions.record_at(k3, 3, None, 300);
        affinity.completions.record_at(k4, 4, Some(b4), 400);
        flush_writes(&affinity).await;
        let before_grow = std::fs::read(&path).unwrap();
        assert_eq!(before_grow.len(), 4 * SLOT_BYTES);

        affinity
            .resize_completion_ring(path.clone(), 6)
            .await
            .unwrap();
        assert_eq!(affinity.completion_status(), (6, 4));
        assert_eq!(std::fs::read(&path).unwrap(), before_grow);

        let (c5, k5) = new_conv_id();
        let b5 = WrapBoundary {
            wrap_count: 6,
            prefix_hash: 0x5005,
        };
        affinity.completions.record_at(k5, 5, Some(b5), 500);
        flush_writes(&affinity).await;
        let after_grow = std::fs::read(&path).unwrap();
        assert_eq!(after_grow.len(), 5 * SLOT_BYTES);
        assert_eq!(&after_grow[..4 * SLOT_BYTES], before_grow.as_slice());
        assert_eq!(
            affinity.last_completed(&c1),
            Some(CompletedState {
                account: 1,
                boundary: None
            })
        );
        assert_eq!(
            affinity.last_completed(&c2),
            Some(CompletedState {
                account: 2,
                boundary: Some(b2)
            })
        );
        assert_eq!(
            affinity.last_completed(&c3),
            Some(CompletedState {
                account: 3,
                boundary: None
            })
        );
        assert_eq!(
            affinity.last_completed(&c4),
            Some(CompletedState {
                account: 4,
                boundary: Some(b4)
            })
        );
        assert_eq!(
            affinity.last_completed(&c5),
            Some(CompletedState {
                account: 5,
                boundary: Some(b5)
            })
        );

        // 2. 调小：物理偏移与时间戳先后不一致、同戳、同键记录，仅保留最新 N 条物理记录及其完整边界
        let shrink_path = dir.file("shrink.bin");
        let (ca, ka) = new_conv_id();
        let (cb, kb) = new_conv_id();
        let (cc, kc) = new_conv_id();
        let (cd, kd) = new_conv_id();
        let ba_new = WrapBoundary {
            wrap_count: 6,
            prefix_hash: 0xA1,
        };
        let ba_old = WrapBoundary {
            wrap_count: 2,
            prefix_hash: 0xA0,
        };
        let bc = WrapBoundary {
            wrap_count: 4,
            prefix_hash: 0,
        };
        let bd = WrapBoundary {
            wrap_count: 8,
            prefix_hash: 0xD4,
        };
        // 物理槽顺序刻意与时间戳不一致：
        // slot 0: (ka, acc=10, ba_new, ts=500) -> 最新
        // slot 1: (kb, acc=20, None,   ts=200) -> 同戳较小偏移（应被淘汰）
        // slot 2: (kc, acc=30, bc,     ts=200) -> 同戳较大偏移（保留，第 3 新）
        // slot 3: (ka, acc=11, ba_old, ts=100) -> 同键旧记录（应被淘汰，但 ka 仍有 slot 0）
        // slot 4: (kd, acc=40, bd,     ts=300) -> 第 2 新
        let mut raw = Vec::new();
        for (k, acc, ts, boundary) in [
            (ka, 10, 500, Some(ba_new)),
            (kb, 20, 200, None),
            (kc, 30, 200, Some(bc)),
            (ka, 11, 100, Some(ba_old)),
            (kd, 40, 300, Some(bd)),
        ] {
            raw.extend_from_slice(
                &Completion {
                    key: k,
                    account: acc,
                    ts_ms: ts,
                    boundary,
                }
                .encode(),
            );
        }
        std::fs::write(&shrink_path, &raw).unwrap();

        let aff_shrink = Arc::new(Affinity::new());
        aff_shrink
            .init_completion_ring(shrink_path.clone(), 5)
            .await;
        aff_shrink
            .resize_completion_ring(shrink_path.clone(), 3)
            .await
            .unwrap();

        assert_eq!(aff_shrink.completion_status(), (3, 3));
        assert_eq!(
            aff_shrink.last_completed(&ca),
            Some(CompletedState {
                account: 10,
                boundary: Some(ba_new)
            })
        );
        assert_eq!(aff_shrink.last_completed(&cb), None);
        assert_eq!(
            aff_shrink.last_completed(&cc),
            Some(CompletedState {
                account: 30,
                boundary: Some(bc)
            })
        );
        assert_eq!(
            aff_shrink.last_completed(&cd),
            Some(CompletedState {
                account: 40,
                boundary: Some(bd)
            })
        );
        assert_eq!(
            std::fs::metadata(&shrink_path).unwrap().len(),
            (3 * SLOT_BYTES) as u64
        );
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&shrink_path)
                .unwrap()
                .permissions()
                .mode()
                & 0o777;
            assert_eq!(mode, 0o600);
        }

        // 重开文件结果一致（整条状态含边界不变）
        let reopened = Affinity::new();
        reopened.init_completion_ring(shrink_path.clone(), 3).await;
        assert_eq!(reopened.completion_status(), (3, 3));
        assert_eq!(
            reopened.last_completed(&ca),
            Some(CompletedState {
                account: 10,
                boundary: Some(ba_new)
            })
        );
        assert_eq!(reopened.last_completed(&cb), None);
        assert_eq!(
            reopened.last_completed(&cc),
            Some(CompletedState {
                account: 30,
                boundary: Some(bc)
            })
        );
        assert_eq!(
            reopened.last_completed(&cd),
            Some(CompletedState {
                account: 40,
                boundary: Some(bd)
            })
        );

        // 3. 调小后仍未满：仍整理一次（清理损坏槽并收紧文件长度）
        let sparse_path = dir.file("sparse.bin");
        let mut sparse_raw = Vec::new();
        sparse_raw.extend_from_slice(&[0u8; SLOT_BYTES]); // 损坏全零槽
        sparse_raw.extend_from_slice(
            &Completion {
                key: ka,
                account: 10,
                ts_ms: 100,
                boundary: Some(ba_new),
            }
            .encode(),
        );
        std::fs::write(&sparse_path, &sparse_raw).unwrap();
        let aff_sparse = Arc::new(Affinity::new());
        aff_sparse
            .init_completion_ring(sparse_path.clone(), 10)
            .await;
        aff_sparse
            .resize_completion_ring(sparse_path.clone(), 5)
            .await
            .unwrap();
        assert_eq!(aff_sparse.completion_status(), (5, 1));
        assert_eq!(
            aff_sparse.last_completed(&ca),
            Some(CompletedState {
                account: 10,
                boundary: Some(ba_new)
            })
        );
        assert_eq!(
            std::fs::metadata(&sparse_path).unwrap().len(),
            SLOT_BYTES as u64
        );

        // 4. 启动超限整理：5 条记录以 capacity=2 启动，自动保留最新 2 条并整理文件
        let boot_path = dir.file("boot-over.bin");
        std::fs::write(&boot_path, &raw).unwrap();
        let aff_boot = Affinity::new();
        aff_boot.init_completion_ring(boot_path.clone(), 2).await;
        assert_eq!(aff_boot.completion_status(), (2, 2));
        assert_eq!(
            aff_boot.last_completed(&ca),
            Some(CompletedState {
                account: 10,
                boundary: Some(ba_new)
            })
        );
        assert_eq!(
            aff_boot.last_completed(&cd),
            Some(CompletedState {
                account: 40,
                boundary: Some(bd)
            })
        );
        assert_eq!(aff_boot.last_completed(&cc), None);
        assert_eq!(aff_boot.last_completed(&cb), None);
        assert_eq!(
            std::fs::metadata(&boot_path).unwrap().len(),
            (2 * SLOT_BYTES) as u64
        );

        // 5. 旧 epoch 排队写不得覆盖缩容后的新槽
        let epoch_path = dir.file("epoch.bin");
        let aff_epoch = Arc::new(Affinity::new());
        aff_epoch.init_completion_ring(epoch_path.clone(), 4).await;
        aff_epoch.completions.record_at(ka, 1, None, 100);
        aff_epoch.completions.record_at(kb, 2, Some(bc), 200);
        aff_epoch.completions.record_at(kc, 3, Some(bd), 300);
        flush_writes(&aff_epoch).await;
        let old_epoch = aff_epoch.completions.ring.lock().epoch;
        let (gate_tx, gate_rx) = tokio::sync::oneshot::channel::<()>();
        let (done_tx, done_rx) = tokio::sync::oneshot::channel::<()>();
        let (_, k_stale) = new_conv_id();
        // 构造一个延迟到缩容之后才执行的旧 epoch 写任务
        aff_epoch.completions.persist_slot(
            SlotWrite::Overwrite(0),
            Completion {
                key: k_stale,
                account: 999,
                ts_ms: 999,
                boundary: Some(ba_new),
            },
            4,
            old_epoch,
            Some(gate_rx),
            done_tx,
        );
        aff_epoch
            .resize_completion_ring(epoch_path.clone(), 2)
            .await
            .unwrap();
        let bytes_after_shrink = std::fs::read(&epoch_path).unwrap();
        assert_eq!(bytes_after_shrink.len(), 2 * SLOT_BYTES);
        // 放行旧 epoch 写任务，等待完成，验证新文件未被旧写篡改
        let _ = gate_tx.send(());
        let _ = done_rx.await;
        assert_eq!(std::fs::read(&epoch_path).unwrap(), bytes_after_shrink);
        assert_eq!(
            aff_epoch.last_completed(&cb),
            Some(CompletedState {
                account: 2,
                boundary: Some(bc)
            })
        );
        assert_eq!(
            aff_epoch.last_completed(&cc),
            Some(CompletedState {
                account: 3,
                boundary: Some(bd)
            })
        );

        // 旧 epoch 写跳过后，新句柄仍可正常写盘并跨重开持久化
        let (c_after, k_after) = new_conv_id();
        aff_epoch
            .completions
            .record_at(k_after, 77, Some(ba_new), 1000);
        flush_writes(&aff_epoch).await;
        let reopened_epoch = Affinity::new();
        reopened_epoch
            .init_completion_ring(epoch_path.clone(), 2)
            .await;
        assert_eq!(reopened_epoch.completion_status(), (2, 2));
        assert_eq!(
            reopened_epoch.last_completed(&c_after),
            Some(CompletedState {
                account: 77,
                boundary: Some(ba_new)
            })
        );
        assert_eq!(
            reopened_epoch.last_completed(&cc),
            Some(CompletedState {
                account: 3,
                boundary: Some(bd)
            })
        );
        assert_eq!(reopened_epoch.last_completed(&cb), None);
    }

    #[tokio::test]
    async fn wrap_history_ring_resize_failure() {
        let dir = TestDir::new("ring-resize-fail");
        let path = dir.file(COMPLETION_FILE);
        let tmp_blocker = temp_ring_path(&path);
        let affinity = Arc::new(Affinity::new());
        affinity.init_completion_ring(path.clone(), 4).await;

        let (c1, k1) = new_conv_id();
        let (c2, k2) = new_conv_id();
        let (c3, k3) = new_conv_id();
        let b3 = WrapBoundary {
            wrap_count: 4,
            prefix_hash: 0x3333,
        };
        affinity.completions.record_at(k1, 1, None, 100);
        affinity.completions.record_at(k2, 2, None, 200);
        affinity.completions.record_at(k3, 3, Some(b3), 300);
        flush_writes(&affinity).await;

        let bytes_before = std::fs::read(&path).unwrap();
        let (cap_before, epoch_before, slots_before, latest_before, oldest_before) = {
            let ring = affinity.completions.ring.lock();
            (
                ring.capacity,
                ring.epoch,
                ring.slots.clone(),
                ring.latest.clone(),
                ring.oldest.peek().copied(),
            )
        };

        // 用同名目录阻断临时文件创建
        std::fs::create_dir(&tmp_blocker).unwrap();
        let res = affinity.resize_completion_ring(path.clone(), 2).await;
        assert!(res.is_err());
        assert!(tmp_blocker.is_dir(), "不得删除阻断目录");

        // 容量、映射、堆、原文件字节完全不变
        {
            let ring = affinity.completions.ring.lock();
            assert_eq!(ring.capacity, cap_before);
            assert_eq!(ring.epoch, epoch_before);
            assert_eq!(ring.slots, slots_before);
            assert_eq!(ring.latest, latest_before);
            assert_eq!(ring.oldest.peek().copied(), oldest_before);
        }
        assert_eq!(std::fs::read(&path).unwrap(), bytes_before);
        assert_eq!(affinity.last_completed_account(&c1), Some(1));
        assert_eq!(affinity.last_completed_account(&c2), Some(2));
        assert_eq!(
            affinity.last_completed(&c3),
            Some(CompletedState {
                account: 3,
                boundary: Some(b3)
            })
        );

        // 解除阻断后仍可继续写入并成功缩容
        std::fs::remove_dir(&tmp_blocker).unwrap();
        let (c4, k4) = new_conv_id();
        let b4 = WrapBoundary {
            wrap_count: 6,
            prefix_hash: 0x4444,
        };
        affinity.completions.record_at(k4, 4, Some(b4), 400);
        flush_writes(&affinity).await;
        assert_eq!(
            std::fs::metadata(&path).unwrap().len(),
            (4 * SLOT_BYTES) as u64
        );
        assert_eq!(
            affinity.last_completed(&c4),
            Some(CompletedState {
                account: 4,
                boundary: Some(b4)
            })
        );

        affinity
            .resize_completion_ring(path.clone(), 2)
            .await
            .unwrap();
        assert_eq!(affinity.completion_status(), (2, 2));
        assert_eq!(affinity.last_completed(&c1), None);
        assert_eq!(affinity.last_completed(&c2), None);
        assert_eq!(
            affinity.last_completed(&c3),
            Some(CompletedState {
                account: 3,
                boundary: Some(b3)
            })
        );
        assert_eq!(
            affinity.last_completed(&c4),
            Some(CompletedState {
                account: 4,
                boundary: Some(b4)
            })
        );

        // 启动超限整理失败时：保留原文件与原有效容量，不用小上限错误寻址
        let over_path = dir.file("boot-over-fail.bin");
        let over_blocker = temp_ring_path(&over_path);
        let mut over_raw = Vec::new();
        let mut over_convs = Vec::new();
        for idx in 0..5u64 {
            let (c, k) = new_conv_id();
            let boundary = Some(WrapBoundary {
                wrap_count: idx as u32 + 2,
                prefix_hash: idx * 97,
            });
            over_convs.push((
                c,
                CompletedState {
                    account: idx + 1,
                    boundary,
                },
            ));
            over_raw.extend_from_slice(
                &Completion {
                    key: k,
                    account: idx + 1,
                    ts_ms: 1000 + idx,
                    boundary,
                }
                .encode(),
            );
        }
        std::fs::write(&over_path, &over_raw).unwrap();
        std::fs::create_dir(&over_blocker).unwrap();
        let aff_over = Affinity::new();
        aff_over.init_completion_ring(over_path.clone(), 2).await;
        assert_eq!(aff_over.completion_status(), (5, 5));
        assert_eq!(std::fs::read(&over_path).unwrap(), over_raw);
        for (c, want) in over_convs {
            assert_eq!(aff_over.last_completed(&c), Some(want));
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn wrap_history_open_ring_refuses_symlink() {
        let dir = TestDir::new("ring-symlink");
        let victim = dir.file("victim.bin");
        std::fs::write(&victim, b"secret-content-must-not-change").unwrap();
        let link = dir.file(COMPLETION_FILE);
        std::os::unix::fs::symlink(&victim, &link).unwrap();

        assert!(open_ring(&link).is_err());
        let affinity = Affinity::new();
        affinity.init_completion_ring(link.clone(), 8).await;
        // 符号链接被拒绝，原文件未被截断或修改，进程降级为纯内存索引
        assert_eq!(
            std::fs::read(&victim).unwrap(),
            b"secret-content-must-not-change"
        );
        assert!(affinity.completions.disk.lock().await.is_none());
        assert_eq!(affinity.completion_status(), (8, 0));
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn wrap_history_open_ring_refuses_hardlink() {
        use std::os::unix::fs::PermissionsExt;

        let dir = TestDir::new("ring-hardlink");
        let legacy = dir.file("last-account.bin");
        let (_, k) = new_conv_id();
        let legacy_bytes = encode_v1_record(k, 7, 1_700_000_000_000);
        std::fs::write(&legacy, legacy_bytes).unwrap();
        std::fs::set_permissions(&legacy, std::fs::Permissions::from_mode(0o644)).unwrap();
        let v2 = dir.file(COMPLETION_FILE);
        std::fs::hard_link(&legacy, &v2).unwrap();

        let err = open_ring(&v2).unwrap_err();
        assert_eq!(err.kind(), std::io::ErrorKind::InvalidInput);
        let affinity = Affinity::new();
        affinity.init_completion_ring(v2.clone(), 8).await;
        // 硬链接被拒绝，原 last-account.bin 的 32B 内容与权限均未被改动，进程降级为纯内存索引
        assert_eq!(std::fs::read(&legacy).unwrap(), legacy_bytes);
        assert_eq!(
            std::fs::metadata(&legacy).unwrap().permissions().mode() & 0o777,
            0o644
        );
        assert!(affinity.completions.disk.lock().await.is_none());
        assert_eq!(affinity.completion_status(), (8, 0));
    }

    fn encode_v1_record(key: u128, account: u64, ts_ms: u64) -> [u8; 32] {
        let mut buf = [0u8; 32];
        buf[0..16].copy_from_slice(&key.to_le_bytes());
        buf[16..24].copy_from_slice(&account.to_le_bytes());
        buf[24..32].copy_from_slice(&ts_ms.to_le_bytes());
        buf
    }

    #[tokio::test]
    async fn persistent_wrap_v1_ignored() {
        // 1. 旧文件 0 / 32 / 96 / 160 B 单独存在时：绝不读取、不建键，启动/追加/缩容后旧字节逐字不变
        for legacy_bytes_len in [0usize, 32, 96, 160] {
            let dir = TestDir::new(&format!("v1-only-{legacy_bytes_len}"));
            let legacy_path = dir.file("last-account.bin");
            let v2_path = dir.file(COMPLETION_FILE);

            let mut legacy_data = Vec::with_capacity(legacy_bytes_len);
            let mut legacy_convs = Vec::new();
            for i in 0..(legacy_bytes_len / 32) {
                let (c, k) = new_conv_id();
                legacy_convs.push(c);
                legacy_data.extend_from_slice(&encode_v1_record(k, i as u64 + 1, 1000 + i as u64));
            }
            assert_eq!(legacy_data.len(), legacy_bytes_len);
            std::fs::write(&legacy_path, &legacy_data).unwrap();

            let affinity = Affinity::new();
            affinity.init_completion_ring(v2_path.clone(), 8).await;
            assert_eq!(affinity.completion_status(), (8, 0));
            assert_eq!(std::fs::metadata(&v2_path).unwrap().len(), 0);
            for c in &legacy_convs {
                assert_eq!(affinity.last_completed(c), None, "不得从旧版文件建立键");
            }
            assert_eq!(std::fs::read(&legacy_path).unwrap(), legacy_data);

            // 向 v2 追加并缩容后，旧文件仍逐字节不变
            let mut v2_convs = Vec::new();
            for idx in 0..3u64 {
                let (c, _) = new_conv_id();
                let b = WrapBoundary {
                    wrap_count: idx as u32 + 2,
                    prefix_hash: 0xABCD + idx,
                };
                affinity.on_completed(&keys(&c, None), idx + 10, Some(b));
                v2_convs.push((
                    c,
                    CompletedState {
                        account: idx + 10,
                        boundary: Some(b),
                    },
                ));
            }
            flush_writes(&affinity).await;
            assert_eq!(std::fs::read(&legacy_path).unwrap(), legacy_data);

            affinity
                .resize_completion_ring(v2_path.clone(), 2)
                .await
                .unwrap();
            assert_eq!(std::fs::read(&legacy_path).unwrap(), legacy_data);
            assert_eq!(affinity.completion_status(), (2, 2));
            assert_eq!(affinity.last_completed(&v2_convs[0].0), None);
            assert_eq!(affinity.last_completed(&v2_convs[1].0), Some(v2_convs[1].1));
            assert_eq!(affinity.last_completed(&v2_convs[2].0), Some(v2_convs[2].1));
            for c in &legacy_convs {
                assert_eq!(affinity.last_completed(c), None);
            }
        }

        // 2. 旧文件（96 B，恰为 48 B 整数倍）与 v2 共存：只重放 v2，旧文件全程不变
        let dir = TestDir::new("v1-v2-coexist");
        let legacy_path = dir.file("last-account.bin");
        let v2_path = dir.file(COMPLETION_FILE);
        let mut legacy_data = Vec::new();
        let mut legacy_convs = Vec::new();
        for i in 0..3u64 {
            let (c, k) = new_conv_id();
            legacy_convs.push(c);
            legacy_data.extend_from_slice(&encode_v1_record(k, i + 1, 2000 + i));
        }
        assert_eq!(legacy_data.len(), 96);
        std::fs::write(&legacy_path, &legacy_data).unwrap();

        let (v2_conv, v2_key) = new_conv_id();
        let v2_boundary = WrapBoundary {
            wrap_count: 6,
            prefix_hash: 0x55AA_55AA,
        };
        let v2_entry = Completion {
            key: v2_key,
            account: 88,
            ts_ms: 3000,
            boundary: Some(v2_boundary),
        }
        .encode();
        std::fs::write(&v2_path, v2_entry).unwrap();

        let affinity = Affinity::new();
        affinity.init_completion_ring(v2_path.clone(), 4).await;
        assert_eq!(affinity.completion_status(), (4, 1));
        assert_eq!(
            affinity.last_completed(&v2_conv),
            Some(CompletedState {
                account: 88,
                boundary: Some(v2_boundary)
            })
        );
        for c in &legacy_convs {
            assert_eq!(affinity.last_completed(c), None);
        }
        assert_eq!(std::fs::read(&legacy_path).unwrap(), legacy_data);

        // 3. v2 为非法文件（目录/损坏）时亦不得回退读取旧文件
        let dir_fail = TestDir::new("v2-bad-no-fallback");
        let legacy_fail = dir_fail.file("last-account.bin");
        let v2_dir_blocker = dir_fail.file(COMPLETION_FILE);
        std::fs::write(&legacy_fail, &legacy_data).unwrap();
        std::fs::create_dir(&v2_dir_blocker).unwrap();
        let aff_fail = Affinity::new();
        aff_fail
            .init_completion_ring(v2_dir_blocker.clone(), 4)
            .await;
        assert_eq!(aff_fail.completion_status(), (4, 0));
        assert!(aff_fail.completions.disk.lock().await.is_none());
        for c in &legacy_convs {
            assert_eq!(aff_fail.last_completed(c), None);
        }
        assert_eq!(std::fs::read(&legacy_fail).unwrap(), legacy_data);
    }
}
