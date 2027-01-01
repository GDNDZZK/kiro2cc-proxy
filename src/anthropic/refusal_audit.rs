//! 拒答记录：审计日志与会话拦截共用同一份，落盘后重启仍然有效
//!
//! 每次上游拒答记一条：元数据集中在 `index.json`，请求原文单独存 `{id}.json`（目录权限 0700、文件权限 0600）。
//! 超过保留条数时删最旧的；上限为 0 时不记录，会话拦截也随之失效。会话拦截命中只累加原记录的次数，
//! 客户端反复重试不会把其它记录挤掉。

use std::borrow::Cow;
use std::collections::{HashSet, VecDeque};
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{LazyLock, Mutex, MutexGuard};

use serde::{Deserialize, Serialize};

pub const DEFAULT_LIMIT: usize = 1000;

const INDEX_FILE: &str = "index.json";
/// 单条请求原文落盘上限（16 MiB），防止异常超大请求导致磁盘与内存膨胀
const MAX_BODY_BYTES: usize = 16 * 1024 * 1024;

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct RefusalEntry {
    pub id: String,
    /// RFC 3339（UTC）
    pub time: String,
    pub model: String,
    pub session: String,
    pub api_key_id: Option<u32>,
    pub credential_id: u64,
    pub message_count: usize,
    /// 被拒请求中用户消息的摘要（会话拦截用）
    pub digest: String,
    /// 上游说明原文
    pub reason: String,
    /// 之后被会话拦截挡下的请求数
    pub intercepted: u64,
    pub last_intercepted: Option<String>,
}

pub(crate) struct NewRefusal<'a> {
    pub model: &'a str,
    pub session: &'a str,
    pub api_key_id: Option<u32>,
    pub credential_id: u64,
    pub message_count: usize,
    pub digest: &'a str,
    pub reason: &'a str,
}

struct Store {
    /// None = 尚未初始化（不记录到磁盘）
    dir: Option<PathBuf>,
    limit: usize,
    /// 旧 → 新
    entries: VecDeque<RefusalEntry>,
}

/// 严格校验记录 ID 为 32 位十六进制字符（UUID simple 格式），杜绝路径穿越或异常文件名
fn is_valid_entry_id(id: &str) -> bool {
    id.len() == 32 && id.bytes().all(|b| b.is_ascii_hexdigit())
}

fn cap_body(body: &[u8]) -> Cow<'_, [u8]> {
    if body.len() <= MAX_BODY_BYTES {
        return Cow::Borrowed(body);
    }
    let mut end = MAX_BODY_BYTES;
    while end > 0 && (body[end] & 0xC0) == 0x80 {
        end -= 1;
    }
    let note = format!(
        "\n\n[truncated: original request body {} bytes exceeded {} bytes limit]",
        body.len(),
        MAX_BODY_BYTES
    );
    let mut out = Vec::with_capacity(end + note.len());
    out.extend_from_slice(&body[..end]);
    out.extend_from_slice(note.as_bytes());
    Cow::Owned(out)
}

fn ensure_private_dir(dir: &Path) -> std::io::Result<()> {
    match std::fs::symlink_metadata(dir) {
        Ok(meta) => {
            if meta.file_type().is_symlink() || !meta.file_type().is_dir() {
                return Err(std::io::Error::new(
                    std::io::ErrorKind::InvalidInput,
                    "refusal audit dir is not a regular directory",
                ));
            }
        }
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
            if let Some(parent) = dir.parent().filter(|p| !p.as_os_str().is_empty()) {
                std::fs::create_dir_all(parent)?;
            }
            let mut builder = std::fs::DirBuilder::new();
            #[cfg(unix)]
            {
                use std::os::unix::fs::DirBuilderExt;
                builder.mode(0o700);
            }
            if let Err(create_err) = builder.create(dir) {
                if create_err.kind() == std::io::ErrorKind::AlreadyExists {
                    let meta = std::fs::symlink_metadata(dir)?;
                    if meta.file_type().is_symlink() || !meta.file_type().is_dir() {
                        return Err(std::io::Error::new(
                            std::io::ErrorKind::InvalidInput,
                            "refusal audit dir is not a regular directory",
                        ));
                    }
                } else {
                    return Err(create_err);
                }
            }
        }
        Err(err) => return Err(err),
    }

    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let meta = std::fs::symlink_metadata(dir)?;
        if meta.file_type().is_symlink() || !meta.file_type().is_dir() {
            return Err(std::io::Error::new(
                std::io::ErrorKind::InvalidInput,
                "refusal audit dir is not a regular directory",
            ));
        }
        let mode = meta.permissions().mode() & 0o777;
        if mode != 0o700 {
            std::fs::set_permissions(dir, std::fs::Permissions::from_mode(0o700))?;
        }
    }
    Ok(())
}

fn read_regular_file(path: &Path) -> std::io::Result<Vec<u8>> {
    let lmeta = std::fs::symlink_metadata(path)?;
    if lmeta.file_type().is_symlink() || !lmeta.file_type().is_file() {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidInput,
            "refusal audit path is not a regular file",
        ));
    }
    let mut file = std::fs::File::open(path)?;
    let fmeta = file.metadata()?;
    if !fmeta.is_file() {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidInput,
            "refusal audit path is not a regular file",
        ));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::MetadataExt;
        if lmeta.dev() != fmeta.dev() || lmeta.ino() != fmeta.ino() {
            return Err(std::io::Error::new(
                std::io::ErrorKind::InvalidInput,
                "refusal audit file changed while opening",
            ));
        }
    }
    let mut buf = Vec::new();
    file.read_to_end(&mut buf)?;
    Ok(buf)
}

fn write_private(path: &Path, bytes: &[u8]) -> std::io::Result<()> {
    match std::fs::symlink_metadata(path) {
        Ok(meta) if meta.file_type().is_file() => {
            std::fs::remove_file(path)?;
        }
        Ok(_) => {
            return Err(std::io::Error::new(
                std::io::ErrorKind::InvalidInput,
                "refusing to overwrite non-regular file or symlink",
            ));
        }
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {}
        Err(err) => return Err(err),
    }

    let mut options = std::fs::OpenOptions::new();
    options.write(true).create_new(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let mut file = options.open(path)?;
    let write_res = (|| -> std::io::Result<()> {
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = file.metadata()?.permissions().mode() & 0o777;
            if mode != 0o600 {
                file.set_permissions(std::fs::Permissions::from_mode(0o600))?;
            }
        }
        file.write_all(bytes)?;
        file.flush()
    })();
    if let Err(err) = write_res {
        drop(file);
        let _ = std::fs::remove_file(path);
        return Err(err);
    }
    Ok(())
}

/// 仅删除普通文件，不删目录也不跟随链接
fn remove_regular_file(path: &Path) {
    if let Ok(meta) = std::fs::symlink_metadata(path)
        && meta.file_type().is_file()
    {
        let _ = std::fs::remove_file(path);
    }
}

/// 清理 `refusal-audit/` 中不在有效索引内的孤立普通 `.json` 文件（不含 `index.json`）
fn cleanup_orphan_files(dir: &Path, entries: &VecDeque<RefusalEntry>) {
    let valid_ids: HashSet<&str> = entries.iter().map(|e| e.id.as_str()).collect();
    let Ok(rd) = std::fs::read_dir(dir) else {
        return;
    };
    for entry in rd.flatten() {
        let Ok(ft) = entry.file_type() else {
            continue;
        };
        if !ft.is_file() {
            continue;
        }
        let name = entry.file_name();
        let Some(name_str) = name.to_str() else {
            continue;
        };
        if name_str == INDEX_FILE {
            continue;
        }
        if let Some(stem) = name_str.strip_suffix(".json")
            && !valid_ids.contains(stem)
        {
            let _ = std::fs::remove_file(entry.path());
        }
    }
}

/// 在 `DISK_LOCK` 保护下将索引快照原子写入 `index.json`
fn save_index_to_disk(dir: &Path, entries: &VecDeque<RefusalEntry>) {
    let target = dir.join(INDEX_FILE);
    let tmp = dir.join("index.json.tmp");
    let result = ensure_private_dir(dir)
        .and_then(|()| {
            if let Ok(meta) = std::fs::symlink_metadata(&target)
                && !meta.file_type().is_file()
            {
                return Err(std::io::Error::new(
                    std::io::ErrorKind::InvalidInput,
                    "refusal audit index path is not a regular file",
                ));
            }
            serde_json::to_vec(entries).map_err(std::io::Error::from)
        })
        .and_then(|bytes| write_private(&tmp, &bytes))
        .and_then(|()| {
            if let Err(err) = std::fs::rename(&tmp, &target) {
                let _ = std::fs::remove_file(&tmp);
                return Err(err);
            }
            Ok(())
        });
    if let Err(e) = result {
        tracing::warn!("保存拒答审计索引失败: {}", e);
    }
}

impl Store {
    /// 启动加载：在 `DISK_LOCK` 下读盘、过滤非法 ID、裁剪超限并清理孤立文件
    fn open_from_disk(dir: PathBuf, limit: usize) -> Self {
        let mut dirty = false;
        let raw_entries: VecDeque<RefusalEntry> = match read_regular_file(&dir.join(INDEX_FILE)) {
            Ok(bytes) => serde_json::from_slice(&bytes).unwrap_or_else(|e| {
                tracing::warn!("拒答审计索引损坏，从空记录开始: {}", e);
                dirty = true;
                VecDeque::new()
            }),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => VecDeque::new(),
            Err(e) => {
                tracing::warn!("读取拒答审计索引失败，从空记录开始: {}", e);
                VecDeque::new()
            }
        };

        let mut entries = VecDeque::with_capacity(raw_entries.len());
        let mut invalid_ids = 0usize;
        for entry in raw_entries {
            if is_valid_entry_id(&entry.id) {
                entries.push_back(entry);
            } else {
                invalid_ids += 1;
                dirty = true;
            }
        }
        if invalid_ids > 0 {
            tracing::warn!(
                invalid_ids,
                "拒答审计索引包含非法记录 ID，已跳过并将在落盘时清理"
            );
        }

        let mut store = Self {
            dir: Some(dir.clone()),
            limit,
            entries,
        };
        let removed = store.trim_mem();
        for old_id in &removed {
            if is_valid_entry_id(old_id) {
                remove_regular_file(&dir.join(format!("{old_id}.json")));
            }
        }
        if std::fs::symlink_metadata(&dir).is_ok_and(|m| m.file_type().is_dir()) {
            cleanup_orphan_files(&dir, &store.entries);
            if dirty || !removed.is_empty() {
                save_index_to_disk(&dir, &store.entries);
            }
        }
        store
    }

    /// 仅在内存中删掉超出上限的最旧记录；返回被删记录的 ID 列表，由调用方在锁外删文件
    fn trim_mem(&mut self) -> Vec<String> {
        let mut removed = Vec::new();
        while self.entries.len() > self.limit {
            let Some(old) = self.entries.pop_front() else {
                break;
            };
            removed.push(old.id);
        }
        removed
    }

    /// 只改内存；落盘与文件删除由调用方在锁外完成
    fn add_mem(&mut self, id: String, new: NewRefusal<'_>) -> Option<Vec<String>> {
        if self.limit == 0 || !is_valid_entry_id(&id) {
            return None;
        }
        self.entries.push_back(RefusalEntry {
            id,
            time: chrono::Utc::now().to_rfc3339(),
            model: new.model.to_string(),
            session: new.session.to_string(),
            api_key_id: new.api_key_id,
            credential_id: new.credential_id,
            message_count: new.message_count,
            digest: new.digest.to_string(),
            reason: new.reason.to_string(),
            intercepted: 0,
            last_intercepted: None,
        });
        Some(self.trim_mem())
    }

    /// 最新的、会话一致且 `matches(消息数, 摘要)` 成立的记录
    fn find(&self, session: &str, matches: impl Fn(usize, &str) -> bool) -> Option<&RefusalEntry> {
        self.entries
            .iter()
            .rev()
            .find(|e| e.session == session && matches(e.message_count, &e.digest))
    }

    fn hit(&mut self, id: &str) {
        if let Some(entry) = self.entries.iter_mut().rev().find(|e| e.id == id) {
            entry.intercepted += 1;
            entry.last_intercepted = Some(chrono::Utc::now().to_rfc3339());
        }
    }

    #[cfg(test)]
    fn detail_from_disk(&self, id: &str) -> std::io::Result<Option<(RefusalEntry, String)>> {
        if !is_valid_entry_id(id) {
            return Ok(None);
        }
        let Some(entry) = self.entries.iter().find(|e| e.id == id).cloned() else {
            return Ok(None);
        };
        if !is_valid_entry_id(&entry.id) {
            return Ok(None);
        }
        let Some(dir) = self.dir.as_ref() else {
            return Ok(None);
        };
        let path = dir.join(format!("{}.json", entry.id));
        let body = read_regular_file(&path)?;
        Ok(Some((entry, String::from_utf8_lossy(&body).into_owned())))
    }
}

/// 热路径无锁读取的保留条数上限（与 `STORE.limit` 保持同步）
static LIMIT: AtomicUsize = AtomicUsize::new(DEFAULT_LIMIT);

/// 串行化所有磁盘读写删（仅在启动与 `spawn_blocking` 中持有；锁序恒为 `DISK_LOCK` → `STORE`）
static DISK_LOCK: LazyLock<Mutex<()>> = LazyLock::new(|| Mutex::new(()));

static STORE: LazyLock<Mutex<Store>> = LazyLock::new(|| {
    Mutex::new(Store {
        dir: None,
        limit: DEFAULT_LIMIT,
        entries: VecDeque::new(),
    })
});

fn disk_lock() -> MutexGuard<'static, ()> {
    DISK_LOCK.lock().unwrap_or_else(|e| e.into_inner())
}

fn store() -> MutexGuard<'static, Store> {
    STORE.lock().unwrap_or_else(|e| e.into_inner())
}

/// 磁盘写入挪出异步工作线程
fn off_runtime(job: impl FnOnce() + Send + 'static) {
    match tokio::runtime::Handle::try_current() {
        Ok(handle) => drop(handle.spawn_blocking(job)),
        Err(_) => job(),
    }
}

fn persist_after_record(id: &str, body: &[u8], removed: Vec<String>) {
    let _disk = disk_lock();
    let (dir, still_present, entries) = {
        let s = store();
        let still_present = s.entries.iter().any(|e| e.id == id);
        (s.dir.clone(), still_present, s.entries.clone())
    };
    let Some(dir) = dir else { return };
    for old_id in &removed {
        if is_valid_entry_id(old_id) {
            remove_regular_file(&dir.join(format!("{old_id}.json")));
        }
    }
    if still_present && is_valid_entry_id(id) {
        let capped = cap_body(body);
        if let Err(e) = ensure_private_dir(&dir)
            .and_then(|()| write_private(&dir.join(format!("{id}.json")), &capped))
        {
            tracing::warn!("写入拒答审计请求内容失败: {}", e);
        }
        save_index_to_disk(&dir, &entries);
    } else if !removed.is_empty()
        && std::fs::symlink_metadata(&dir).is_ok_and(|m| m.file_type().is_dir())
    {
        save_index_to_disk(&dir, &entries);
    }
}

fn persist_index_snapshot() {
    let _disk = disk_lock();
    let (dir, entries) = {
        let s = store();
        (s.dir.clone(), s.entries.clone())
    };
    if let Some(dir) = dir {
        save_index_to_disk(&dir, &entries);
    }
}

/// 启动时调用：载入已有记录
pub fn init(dir: PathBuf, limit: usize) {
    let _disk = disk_lock();
    let loaded = Store::open_from_disk(dir, limit);
    LIMIT.store(limit, Ordering::Relaxed);
    *store() = loaded;
}

/// 无锁读取当前保留条数上限（热路径用）
pub fn limit() -> usize {
    LIMIT.load(Ordering::Relaxed)
}

/// 调整保留条数上限并同步清理磁盘上的超出文件（建议在 `spawn_blocking` 中调用）
pub fn set_limit(limit: usize) {
    let _disk = disk_lock();
    let (dir, removed) = {
        let mut s = store();
        s.limit = limit;
        LIMIT.store(limit, Ordering::Relaxed);
        let removed = s.trim_mem();
        (s.dir.clone(), removed)
    };
    let Some(dir) = dir else { return };
    for old_id in &removed {
        if is_valid_entry_id(old_id) {
            remove_regular_file(&dir.join(format!("{old_id}.json")));
        }
    }
    let dir_exists = std::fs::symlink_metadata(&dir).is_ok_and(|m| m.file_type().is_dir());
    if limit == 0 && dir_exists {
        cleanup_orphan_files(&dir, &VecDeque::new());
    }
    if !removed.is_empty() || (limit == 0 && dir_exists) {
        let entries = store().entries.clone();
        save_index_to_disk(&dir, &entries);
    }
}

/// 记一条拒答。内存立即生效（紧接着的重试就能拦到），磁盘写入在后台
pub(crate) fn record(new: NewRefusal<'_>, body: bytes::Bytes) {
    if limit() == 0 {
        return;
    }
    let id = uuid::Uuid::new_v4().simple().to_string();
    let Some(removed) = store().add_mem(id.clone(), new) else {
        return;
    };
    off_runtime(move || persist_after_record(&id, &body, removed));
}

/// 查找可拦截的记录，返回上游原文；命中时累加该记录的拦截次数
pub(crate) fn intercept(session: &str, matches: impl Fn(usize, &str) -> bool) -> Option<String> {
    let mut s = store();
    let (id, reason) = s
        .find(session, matches)
        .map(|e| (e.id.clone(), e.reason.clone()))?;
    s.hit(&id);
    drop(s);
    off_runtime(persist_index_snapshot);
    Some(reason)
}

/// 全部记录，新 → 旧
pub fn list() -> Vec<RefusalEntry> {
    store().entries.iter().rev().cloned().collect()
}

/// 单条记录与请求原文：记录不存在返回 `Ok(None)`，读正文文件出错返回 `Err`（建议在 `spawn_blocking` 中调用）
pub fn detail(id: &str) -> std::io::Result<Option<(RefusalEntry, String)>> {
    if !is_valid_entry_id(id) {
        return Ok(None);
    }
    let _disk = disk_lock();
    let (entry, dir) = {
        let s = store();
        let entry = s.entries.iter().find(|e| e.id == id).cloned();
        (entry, s.dir.clone())
    };
    let Some(entry) = entry else {
        return Ok(None);
    };
    if !is_valid_entry_id(&entry.id) {
        return Ok(None);
    }
    let Some(dir) = dir else {
        return Ok(None);
    };
    let path = dir.join(format!("{}.json", entry.id));
    let body = read_regular_file(&path)?;
    Ok(Some((entry, String::from_utf8_lossy(&body).into_owned())))
}

#[cfg(test)]
mod tests {
    use super::*;

    const ID_A: &str = "0000000000000000000000000000000a";
    const ID_B: &str = "0000000000000000000000000000000b";
    const ID_C: &str = "0000000000000000000000000000000c";

    fn new(reason: &str) -> NewRefusal<'_> {
        NewRefusal {
            model: "m",
            session: "s",
            api_key_id: Some(1),
            credential_id: 2,
            message_count: 3,
            digest: "d",
            reason,
        }
    }

    fn add_and_persist(store: &mut Store, id: &str, reason: &str, body: &[u8]) {
        let removed = store.add_mem(id.to_string(), new(reason)).unwrap();
        let dir = store.dir.as_ref().unwrap();
        for old in &removed {
            remove_regular_file(&dir.join(format!("{old}.json")));
        }
        ensure_private_dir(dir).unwrap();
        write_private(&dir.join(format!("{id}.json")), &cap_body(body)).unwrap();
        save_index_to_disk(dir, &store.entries);
    }

    #[test]
    fn keeps_newest_entries_and_survives_reload() {
        let dir = std::env::temp_dir().join(format!("refusal-audit-{}", uuid::Uuid::new_v4()));
        let mut store = Store::open_from_disk(dir.clone(), 2);
        for (id, label) in [(ID_A, "a"), (ID_B, "b"), (ID_C, "c")] {
            add_and_persist(&mut store, id, label, label.as_bytes());
        }
        store.hit(ID_C);
        save_index_to_disk(&dir, &store.entries);
        assert!(!dir.join(format!("{ID_A}.json")).exists());
        assert!(store.detail_from_disk(ID_A).unwrap().is_none());

        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let dir_mode = std::fs::metadata(&dir).unwrap().permissions().mode() & 0o777;
            assert_eq!(dir_mode, 0o700);
            let file_mode = std::fs::metadata(dir.join(format!("{ID_C}.json")))
                .unwrap()
                .permissions()
                .mode()
                & 0o777;
            assert_eq!(file_mode, 0o600);
        }

        let store = Store::open_from_disk(dir.clone(), 2);
        let (entry, body) = store.detail_from_disk(ID_C).unwrap().unwrap();
        assert_eq!((entry.intercepted, body.as_str()), (1, "c"));
        assert_eq!(store.entries.len(), 2);
        // 重启后仍能用于拦截
        let found = store.find("s", |count, digest| count == 3 && digest == "d");
        assert_eq!(found.map(|e| e.reason.as_str()), Some("c"));

        let store = Store::open_from_disk(dir.clone(), 0);
        assert!(store.entries.is_empty() && !dir.join(format!("{ID_C}.json")).exists());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn rejects_invalid_ids_cleans_orphans_and_propagates_detail_errors() {
        let dir = std::env::temp_dir().join(format!("refusal-audit-sec-{}", uuid::Uuid::new_v4()));
        let mut store = Store::open_from_disk(dir.clone(), 4);
        add_and_persist(&mut store, ID_A, "a", b"payload-a");

        // 注入非法 ID 索引项与孤立普通 .json 文件及子目录
        let mut bad_entries = store.entries.clone();
        bad_entries.push_back(RefusalEntry {
            id: "../escape".to_string(),
            time: chrono::Utc::now().to_rfc3339(),
            model: "m".to_string(),
            session: "s".to_string(),
            api_key_id: None,
            credential_id: 1,
            message_count: 1,
            digest: "d".to_string(),
            reason: "bad".to_string(),
            intercepted: 0,
            last_intercepted: None,
        });
        save_index_to_disk(&dir, &bad_entries);
        let orphan_file = dir.join("deadbeefdeadbeefdeadbeefdeadbeef.json");
        std::fs::write(&orphan_file, b"orphan").unwrap();
        let nested_dir = dir.join("keepdir.json");
        std::fs::create_dir(&nested_dir).unwrap();

        // 重开后应过滤非法 ID、删除孤立普通文件，保留子目录
        let reopened = Store::open_from_disk(dir.clone(), 4);
        assert_eq!(reopened.entries.len(), 1);
        assert_eq!(reopened.entries[0].id, ID_A);
        assert!(!orphan_file.exists());
        assert!(nested_dir.is_dir());
        assert!(reopened.detail_from_disk("../escape").unwrap().is_none());
        assert!(reopened.detail_from_disk("not-32-hex").unwrap().is_none());

        // 删除正文文件后，detail 应返回 Err 而非 Ok(Some((_, "")))
        std::fs::remove_file(dir.join(format!("{ID_A}.json"))).unwrap();
        assert!(reopened.detail_from_disk(ID_A).is_err());

        // limit == 0 启动时清理所有孤立普通 .json 文件
        let leftover = dir.join(format!("{ID_B}.json"));
        std::fs::write(&leftover, b"leftover").unwrap();
        let zero_store = Store::open_from_disk(dir.clone(), 0);
        assert!(zero_store.entries.is_empty());
        assert!(!leftover.exists());
        assert!(nested_dir.is_dir());

        std::fs::remove_dir_all(dir).unwrap();
    }

    #[cfg(unix)]
    #[test]
    fn write_private_refuses_symlinks() {
        let dir = std::env::temp_dir().join(format!("refusal-audit-sym-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(&dir).unwrap();
        let victim = dir.join("victim.txt");
        std::fs::write(&victim, b"untouched").unwrap();
        let link = dir.join("link.json");
        std::os::unix::fs::symlink(&victim, &link).unwrap();

        assert!(write_private(&link, b"overwrite").is_err());
        assert_eq!(std::fs::read(&victim).unwrap(), b"untouched");
        assert!(read_regular_file(&link).is_err());

        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn cap_body_truncates_oversized_payload_at_utf8_boundary() {
        let small = b"hello";
        assert!(matches!(cap_body(small), Cow::Borrowed(b) if b == small));

        // 构造恰好在多字节 UTF-8 字符处越过 MAX_BODY_BYTES 的内容
        let mut big = vec![b'a'; MAX_BODY_BYTES - 1];
        big.extend_from_slice("中".as_bytes()); // 3 字节，跨越边界
        big.extend_from_slice(b"tail");
        let capped = cap_body(&big);
        let text = std::str::from_utf8(&capped).expect("truncated body must remain valid UTF-8");
        assert!(text.ends_with("bytes limit]"));
        assert!(text.contains("truncated:"));
    }
}
