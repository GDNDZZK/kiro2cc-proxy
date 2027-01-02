// Copyright (c) 2026 Harllan He. Licensed under MIT.
//! Admin 凭据管理端点：凭据列表/启停/优先级调整/重置启用/余额查询等 REST 处理函数。

use axum::{
    Json,
    extract::{Path, State},
    response::IntoResponse,
};

use crate::kiro::token_manager::{MAX_HAMMER_SWITCH_SECS, MIN_HAMMER_SWITCH_SECS};
use crate::model::config::UpstreamApi;

use super::{
    middleware::AdminState,
    types::{
        AddCredentialRequest, AdminErrorResponse, SetDisabledRequest, SetHammerModeRequest,
        SetIgnoreHealthRequest, SetLoadBalancingModeRequest, SetPriorityRequest, SuccessResponse,
        UpdateCredentialRequest,
    },
};

/// GET /api/admin/credentials
/// 获取所有账号状态
pub async fn get_all_credentials(State(state): State<AdminState>) -> impl IntoResponse {
    let response = state.service.get_all_credentials();
    Json(response)
}

/// POST /api/admin/credentials/:id/disabled
/// 设置账号禁用状态
pub async fn set_credential_disabled(
    State(state): State<AdminState>,
    Path(id): Path<u64>,
    Json(payload): Json<SetDisabledRequest>,
) -> impl IntoResponse {
    match state.service.set_disabled(id, payload.disabled).await {
        Ok(_) => {
            let action = if payload.disabled { "禁用" } else { "启用" };
            Json(SuccessResponse::new(format!("账号 #{} 已{}", id, action))).into_response()
        }
        Err(e) => (e.status_code(), Json(e.into_response())).into_response(),
    }
}

/// POST /api/admin/credentials/:id/priority
/// 设置账号优先级
pub async fn set_credential_priority(
    State(state): State<AdminState>,
    Path(id): Path<u64>,
    Json(payload): Json<SetPriorityRequest>,
) -> impl IntoResponse {
    match state.service.set_priority(id, payload.priority) {
        Ok(_) => Json(SuccessResponse::new(format!(
            "账号 #{} 优先级已设置为 {}",
            id, payload.priority
        )))
        .into_response(),
        Err(e) => (e.status_code(), Json(e.into_response())).into_response(),
    }
}

/// POST /api/admin/credentials/:id/reset
/// 重置失败计数并重新启用
pub async fn reset_failure_count(
    State(state): State<AdminState>,
    Path(id): Path<u64>,
) -> impl IntoResponse {
    match state.service.reset_and_enable(id).await {
        Ok(_) => Json(SuccessResponse::new(format!(
            "账号 #{} 失败计数已重置并重新启用",
            id
        )))
        .into_response(),
        Err(e) => (e.status_code(), Json(e.into_response())).into_response(),
    }
}

/// POST /api/admin/credentials/:id/reset-state
/// 重置账号的运行时健康状态（冷却、降级、待验证、失败计数），不改变禁用状态
pub async fn reset_credential_state(
    State(state): State<AdminState>,
    Path(id): Path<u64>,
) -> impl IntoResponse {
    match state.service.reset_state(id) {
        Ok(_) => Json(SuccessResponse::new(format!("账号 #{} 状态已重置", id))).into_response(),
        Err(e) => (e.status_code(), Json(e.into_response())).into_response(),
    }
}

/// PUT /api/admin/routing/ignore-health
/// 开关选号无视账号冷却与降级（仅运行时，重启后关闭）
pub async fn set_ignore_health(
    State(state): State<AdminState>,
    Json(payload): Json<SetIgnoreHealthRequest>,
) -> impl IntoResponse {
    state.service.set_ignore_health(payload.enabled);
    let action = if payload.enabled { "开启" } else { "关闭" };
    Json(SuccessResponse::new(format!(
        "已{}无视账号冷却与降级",
        action
    )))
}

/// PUT /api/admin/routing/hammer-mode
/// 开关或调整强制灌号模式（仅运行时，重启后关闭）
pub async fn set_hammer_mode(
    State(state): State<AdminState>,
    Json(payload): Json<SetHammerModeRequest>,
) -> impl IntoResponse {
    if payload.enabled.is_none() && payload.switch_after_secs.is_none() {
        let error = AdminErrorResponse::invalid_request("至少需指定 enabled 或 switchAfterSecs");
        return (axum::http::StatusCode::BAD_REQUEST, Json(error)).into_response();
    }
    if let Some(secs) = payload.switch_after_secs
        && !(MIN_HAMMER_SWITCH_SECS..=MAX_HAMMER_SWITCH_SECS).contains(&secs)
    {
        let error = AdminErrorResponse::invalid_request(format!(
            "switchAfterSecs 须在 {MIN_HAMMER_SWITCH_SECS}..={MAX_HAMMER_SWITCH_SECS} 秒范围内"
        ));
        return (axum::http::StatusCode::BAD_REQUEST, Json(error)).into_response();
    }

    let current = state
        .service
        .set_hammer_mode(payload.enabled, payload.switch_after_secs);
    let message = match payload.enabled {
        Some(true) => format!(
            "已开启强制灌号（单号超时 {} 秒切换）",
            current.switch_after_secs
        ),
        Some(false) => "已关闭强制灌号".to_string(),
        None => format!("强制灌号切号超时已设为 {} 秒", current.switch_after_secs),
    };
    Json(SuccessResponse::new(message)).into_response()
}

/// GET /api/admin/credentials/:id/balance
/// 获取指定账号的余额
pub async fn get_credential_balance(
    State(state): State<AdminState>,
    Path(id): Path<u64>,
) -> impl IntoResponse {
    match state.service.get_balance(id).await {
        Ok(response) => Json(response).into_response(),
        Err(e) => (e.status_code(), Json(e.into_response())).into_response(),
    }
}

/// POST /api/admin/credentials
/// 添加新账号
pub async fn add_credential(
    State(state): State<AdminState>,
    Json(payload): Json<AddCredentialRequest>,
) -> impl IntoResponse {
    match state.service.add_credential(payload).await {
        Ok(response) => Json(response).into_response(),
        Err(e) => (e.status_code(), Json(e.into_response())).into_response(),
    }
}

/// DELETE /api/admin/credentials/:id
/// 删除账号
pub async fn delete_credential(
    State(state): State<AdminState>,
    Path(id): Path<u64>,
) -> impl IntoResponse {
    match state.service.delete_credential(id).await {
        Ok(_) => Json(SuccessResponse::new(format!("账号 #{} 已删除", id))).into_response(),
        Err(e) => (e.status_code(), Json(e.into_response())).into_response(),
    }
}

/// PUT /api/admin/credentials/:id
/// 更新账号配置
pub async fn update_credential(
    State(state): State<AdminState>,
    Path(id): Path<u64>,
    Json(payload): Json<UpdateCredentialRequest>,
) -> impl IntoResponse {
    match state.service.update_credential(id, payload).await {
        Ok(_) => Json(SuccessResponse::new(format!("账号 #{} 已更新", id))).into_response(),
        Err(e) => (e.status_code(), Json(e.into_response())).into_response(),
    }
}

/// GET /api/admin/config/load-balancing
/// 获取负载均衡模式
pub async fn get_load_balancing_mode(State(state): State<AdminState>) -> impl IntoResponse {
    let response = state.service.get_load_balancing_mode();
    Json(response)
}

/// PUT /api/admin/config/load-balancing
/// 设置负载均衡模式
pub async fn set_load_balancing_mode(
    State(state): State<AdminState>,
    Json(payload): Json<SetLoadBalancingModeRequest>,
) -> impl IntoResponse {
    match state.service.set_load_balancing_mode(payload) {
        Ok(response) => Json(response).into_response(),
        Err(e) => (e.status_code(), Json(e.into_response())).into_response(),
    }
}

/// 将 API Key 脱敏显示（保留前半部分 + ***）
fn mask_key(key: &str) -> String {
    let visible = key.chars().count() / 2;
    let masked: String = key.chars().take(visible).collect();
    format!("{}***", masked)
}

/// GET /api/admin/config/auth-keys
/// 获取当前认证密钥（脱敏显示）
pub async fn get_auth_keys(State(state): State<AdminState>) -> impl IntoResponse {
    let admin_psw = mask_key(&state.admin_psw.read());

    Json(super::types::AuthKeysResponse { admin_psw })
}

/// PUT /api/admin/config/auth-keys
/// 修改认证密钥（运行时生效并持久化到 config.json）
pub async fn set_auth_keys(
    State(state): State<AdminState>,
    Json(payload): Json<super::types::SetAuthKeysRequest>,
) -> impl IntoResponse {
    // 验证输入
    if let Some(ref key) = payload.admin_psw
        && key.trim().is_empty()
    {
        let error = super::types::AdminErrorResponse::invalid_request(
            "adminPsw 不能为空（Admin Password）",
        );
        return (
            axum::http::StatusCode::BAD_REQUEST,
            Json(serde_json::json!(error)),
        )
            .into_response();
    }

    // 更新运行时值
    if let Some(ref new_admin_psw) = payload.admin_psw {
        *state.admin_psw.write() = new_admin_psw.clone();
    }

    // 持久化到 config.json（persist_lock 防止与其他 PUT 并发覆盖）
    let _guard = state.persist_lock.lock();
    if let Some(ref config_path) = state.config_path
        && let Err(e) = persist_auth_keys(config_path, &payload.admin_psw)
    {
        tracing::error!("持久化认证密钥失败: {}", e);
        let error = super::types::AdminErrorResponse::internal_error("持久化失败，但运行时已生效");
        return (
            axum::http::StatusCode::INTERNAL_SERVER_ERROR,
            Json(serde_json::json!(error)),
        )
            .into_response();
    }

    Json(SuccessResponse::new("认证密钥已更新")).into_response()
}

/// GET /api/admin/config/suggestion-mode
/// 获取 Suggestion Mode 输入建议请求放行开关
pub async fn get_suggestion_mode(State(state): State<AdminState>) -> impl IntoResponse {
    let enabled = state
        .suggestion_mode
        .as_ref()
        .map(|f| f.load(std::sync::atomic::Ordering::Relaxed))
        .unwrap_or(false);
    Json(super::types::SuggestionModeResponse { enabled })
}

/// PUT /api/admin/config/suggestion-mode
/// 设置 Suggestion Mode 输入建议请求放行开关（运行时热切换并持久化到 config.json）
pub async fn set_suggestion_mode(
    State(state): State<AdminState>,
    Json(payload): Json<super::types::SetSuggestionModeRequest>,
) -> impl IntoResponse {
    let Some(flag) = &state.suggestion_mode else {
        let error = super::types::AdminErrorResponse::internal_error("Suggestion Mode 开关未启用");
        return (
            axum::http::StatusCode::SERVICE_UNAVAILABLE,
            Json(serde_json::json!(error)),
        )
            .into_response();
    };

    // 持久化到 config.json（重启后保持；persist_lock 防止与其他 PUT 并发覆盖）。
    // 热更新在锁内执行：保证「内存顺序与磁盘顺序一致」，避免并发请求出现
    // 内存为后值、磁盘为先值 → 重启后设置回退。
    let _guard = state.persist_lock.lock();
    flag.store(payload.enabled, std::sync::atomic::Ordering::Relaxed);
    if let Some(ref config_path) = state.config_path
        && let Err(e) = persist_suggestion_mode(config_path, payload.enabled)
    {
        tracing::error!("持久化 Suggestion Mode 开关失败: {}", e);
        let error = super::types::AdminErrorResponse::internal_error("持久化失败，但运行时已生效");
        return (
            axum::http::StatusCode::INTERNAL_SERVER_ERROR,
            Json(serde_json::json!(error)),
        )
            .into_response();
    }

    Json(SuccessResponse::new(if payload.enabled {
        "Suggestion Mode 已放行"
    } else {
        "Suggestion Mode 已拦截"
    }))
    .into_response()
}

/// GET /api/admin/config/client-token-passthrough
/// 获取客户端 token 直通开关
pub async fn get_client_token_passthrough() -> impl IntoResponse {
    Json(super::types::ClientTokenPassthroughResponse {
        enabled: crate::anthropic::client_token_passthrough_enabled(),
    })
}

/// PUT /api/admin/config/client-token-passthrough
/// 设置客户端 token 直通开关（运行时热切换并持久化到 config.json）
pub async fn set_client_token_passthrough(
    State(state): State<AdminState>,
    Json(payload): Json<super::types::SetClientTokenPassthroughRequest>,
) -> impl IntoResponse {
    // 持久化到 config.json（重启后保持；persist_lock 防止与其他 PUT 并发覆盖）。
    // 热更新在锁内执行，保证内存与磁盘写入顺序一致（见 set_suggestion_mode 注释）。
    let _guard = state.persist_lock.lock();
    crate::anthropic::set_client_token_passthrough(payload.enabled);
    if let Some(ref config_path) = state.config_path
        && let Err(e) = persist_client_token_passthrough(config_path, payload.enabled)
    {
        tracing::error!("持久化客户端 token 直通开关失败: {}", e);
        let error = super::types::AdminErrorResponse::internal_error("持久化失败，但运行时已生效");
        return (
            axum::http::StatusCode::INTERNAL_SERVER_ERROR,
            Json(serde_json::json!(error)),
        )
            .into_response();
    }

    Json(SuccessResponse::new(if payload.enabled {
        "客户端 token 直通已开启"
    } else {
        "客户端 token 直通已关闭"
    }))
    .into_response()
}

/// GET /api/admin/config/thinking-as-text
/// 获取思考文本化开关
pub async fn get_thinking_as_text() -> impl IntoResponse {
    Json(super::types::ThinkingAsTextResponse {
        enabled: crate::anthropic::thinking_as_text_enabled(),
    })
}

/// PUT /api/admin/config/thinking-as-text
/// 设置思考文本化开关（运行时热切换并持久化到 config.json；仅影响之后的新请求）
pub async fn set_thinking_as_text(
    State(state): State<AdminState>,
    Json(payload): Json<super::types::SetThinkingAsTextRequest>,
) -> impl IntoResponse {
    // 热更新在锁内执行，保证内存与磁盘写入顺序一致（见 set_suggestion_mode 注释）
    let _guard = state.persist_lock.lock();
    crate::anthropic::set_thinking_as_text(payload.enabled);
    if let Some(ref config_path) = state.config_path
        && let Err(e) = persist_thinking_as_text(config_path, payload.enabled)
    {
        tracing::error!("持久化思考文本化开关失败: {}", e);
        let error = super::types::AdminErrorResponse::internal_error("持久化失败，但运行时已生效");
        return (
            axum::http::StatusCode::INTERNAL_SERVER_ERROR,
            Json(serde_json::json!(error)),
        )
            .into_response();
    }

    Json(SuccessResponse::new(if payload.enabled {
        "思考文本化已开启"
    } else {
        "思考文本化已关闭"
    }))
    .into_response()
}

/// 将思考文本化开关写回 config.json
fn persist_thinking_as_text(config_path: &std::path::Path, enabled: bool) -> anyhow::Result<()> {
    persist_config_field(config_path, |json| {
        json["thinkingAsText"] = serde_json::Value::Bool(enabled);
    })
}

/// GET /api/admin/config/dump-kiro-body
/// 获取 Kiro 请求体落盘取证开关
pub async fn get_dump_kiro_body() -> impl IntoResponse {
    Json(super::types::DumpKiroBodyResponse {
        enabled: crate::anthropic::kiro_body_dump_enabled(),
    })
}

/// PUT /api/admin/config/dump-kiro-body
/// 设置 Kiro 请求体落盘取证开关（运行时热切换并持久化到 config.json；仅影响之后的新请求）
pub async fn set_dump_kiro_body(
    State(state): State<AdminState>,
    Json(payload): Json<super::types::SetDumpKiroBodyRequest>,
) -> impl IntoResponse {
    // 热更新在锁内执行，保证内存与磁盘写入顺序一致（见 set_suggestion_mode 注释）
    let _guard = state.persist_lock.lock();
    crate::anthropic::set_kiro_body_dump_enabled(payload.enabled);
    if payload.enabled {
        // 与 main.rs 启动时开启的告警保持一致：落盘含完整请求内容（可能含敏感信息），定位后应关闭
        tracing::warn!(
            "已开启 Kiro 请求体落盘取证（热切换）：请求体将写入 app/config/kiro-body-dump/，包含完整对话内容与凭据信息，定位问题后请及时关闭"
        );
    }
    if let Some(ref config_path) = state.config_path
        && let Err(e) = persist_dump_kiro_body(config_path, payload.enabled)
    {
        tracing::error!("持久化 Kiro 请求体落盘开关失败: {}", e);
        // 显式区分运行时生效与持久化结果，避免客户端仅凭 500 误判开关未生效
        let error = serde_json::json!({
            "success": false,
            "message": "持久化失败，但运行时已生效",
            "runtimeEnabled": payload.enabled,
            "persisted": false,
        });
        return (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response();
    }

    Json(SuccessResponse::new(if payload.enabled {
        "Kiro 请求体落盘已开启"
    } else {
        "Kiro 请求体落盘已关闭"
    }))
    .into_response()
}

/// 将 Kiro 请求体落盘取证开关写回 config.json
fn persist_dump_kiro_body(config_path: &std::path::Path, enabled: bool) -> anyhow::Result<()> {
    persist_config_field(config_path, |json| {
        json["dumpKiroBody"] = serde_json::Value::Bool(enabled);
    })
}

/// 将 Suggestion Mode 开关写回 config.json
fn persist_suggestion_mode(config_path: &std::path::Path, enabled: bool) -> anyhow::Result<()> {
    persist_config_field(config_path, |json| {
        json["forwardSuggestionMode"] = serde_json::Value::Bool(enabled);
    })
}

/// GET /api/admin/config/refusal-guard
/// 获取拒答会话拦截模式
pub async fn get_refusal_guard() -> impl IntoResponse {
    Json(super::types::RefusalGuardConfig {
        mode: crate::anthropic::refusal_guard::refusal_guard_mode(),
    })
}

/// PUT /api/admin/config/refusal-guard
/// 设置拒答会话拦截模式（运行时热切换并持久化到 config.json）
pub async fn set_refusal_guard(
    State(state): State<AdminState>,
    Json(payload): Json<super::types::RefusalGuardConfig>,
) -> impl IntoResponse {
    let persist_lock = state.persist_lock.clone();
    let config_path = state.config_path.clone();
    let mode = payload.mode;
    let result = tokio::task::spawn_blocking(move || {
        // 热更新在锁内执行，保证内存与磁盘写入顺序一致（见 set_suggestion_mode 注释）
        let _guard = persist_lock.lock();
        crate::anthropic::refusal_guard::set_refusal_guard_mode(mode);
        if let Some(ref cfg_path) = config_path
            && let Err(e) = persist_config_field(cfg_path, |json| {
                json["refusalGuard"] = serde_json::json!(mode);
            })
        {
            tracing::error!("持久化拒答拦截模式失败: {}", e);
            return Err(super::types::AdminErrorResponse::internal_error(
                "持久化失败，但运行时已生效",
            ));
        }
        Ok(())
    })
    .await;
    match result {
        Ok(Ok(())) => Json(SuccessResponse::new("拒答拦截设置已保存")).into_response(),
        Ok(Err(error)) => {
            (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response()
        }
        Err(err) => {
            tracing::error!(error = %err, "更新拒答拦截模式后台任务异常");
            let error = AdminErrorResponse::internal_error("保存拒答拦截设置失败");
            (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response()
        }
    }
}

/// GET /api/admin/config/wrap-history-on-account-switch
/// 获取换号时将历史转成文本的开关、记录上限与当前去重会话数
pub async fn get_wrap_history(State(state): State<AdminState>) -> impl IntoResponse {
    let Some(affinity) = &state.affinity else {
        let error = AdminErrorResponse::internal_error("会话亲和状态未初始化");
        return (axum::http::StatusCode::SERVICE_UNAVAILABLE, Json(error)).into_response();
    };
    let (capacity, entry_count) = affinity.completion_status();
    Json(super::types::WrapHistoryResponse {
        enabled: affinity.wrap_history_on_account_switch(),
        capacity,
        entry_count,
    })
    .into_response()
}

/// 串行化换号历史设置更新：先 `.await` 调容（不持 `persist_lock`），再进 `spawn_blocking` 持久化配置（不碰 `disk`），
/// 彻底消除 `persist_lock` 与 `disk` 跨池互相等待的饥饿死锁风险
static WRAP_HISTORY_UPDATE_LOCK: std::sync::LazyLock<tokio::sync::Mutex<()>> =
    std::sync::LazyLock::new(|| tokio::sync::Mutex::new(()));

/// PUT /api/admin/config/wrap-history-on-account-switch
/// 开关换号历史包裹和/或热调整上次完成账号记录上限，并持久化到 config.json
pub async fn set_wrap_history(
    State(state): State<AdminState>,
    payload: Result<
        Json<super::types::SetWrapHistoryRequest>,
        axum::extract::rejection::JsonRejection,
    >,
) -> impl IntoResponse {
    let Some(affinity) = state.affinity.clone() else {
        let error = AdminErrorResponse::internal_error("会话亲和状态未初始化");
        return (axum::http::StatusCode::SERVICE_UNAVAILABLE, Json(error)).into_response();
    };
    let payload = match payload {
        Ok(Json(p)) => p,
        Err(_) => {
            let error = AdminErrorResponse::invalid_request("请求体格式无效");
            return (axum::http::StatusCode::BAD_REQUEST, Json(error)).into_response();
        }
    };
    if payload.enabled.is_none() && payload.capacity.is_none() {
        let error = AdminErrorResponse::invalid_request("至少需指定 enabled 或 capacity");
        return (axum::http::StatusCode::BAD_REQUEST, Json(error)).into_response();
    }
    if let Some(cap) = payload.capacity
        && !crate::model::config::is_valid_last_account_capacity(cap)
    {
        let error = AdminErrorResponse::invalid_request("capacity 须为有效正整数");
        return (axum::http::StatusCode::BAD_REQUEST, Json(error)).into_response();
    }

    let _update_guard = WRAP_HISTORY_UPDATE_LOCK.lock().await;
    let config_path = state.config_path.clone();

    // 第一阶段：如需调容，先异步调容（不持有 persist_lock）
    if let Some(cap) = payload.capacity {
        let (current_cap, _) = affinity.completion_status();
        if cap != current_cap {
            let ring_path = if cap < current_cap {
                let Some(ref cfg_path) = config_path else {
                    let error =
                        AdminErrorResponse::internal_error("无法定位 last-account-v2.bin 路径");
                    return (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error))
                        .into_response();
                };
                let parent = cfg_path
                    .parent()
                    .filter(|p| !p.as_os_str().is_empty())
                    .unwrap_or_else(|| std::path::Path::new("."));
                parent.join(crate::kiro::affinity::COMPLETION_FILE)
            } else {
                config_path
                    .as_deref()
                    .and_then(|p| p.parent())
                    .filter(|p| !p.as_os_str().is_empty())
                    .unwrap_or_else(|| std::path::Path::new("."))
                    .join(crate::kiro::affinity::COMPLETION_FILE)
            };
            if let Err(err) = affinity.resize_completion_ring(ring_path, cap).await {
                if err.kind() == std::io::ErrorKind::WouldBlock {
                    let error = AdminErrorResponse::new("conflict", "记录表正在并发更新，请重试");
                    return (axum::http::StatusCode::CONFLICT, Json(error)).into_response();
                }
                tracing::error!(error = %err, "调整 last-account-v2.bin 容量失败");
                let error = AdminErrorResponse::internal_error("调整上次完成账号记录上限失败");
                return (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error))
                    .into_response();
            }
        }
    }

    // 第二阶段：调容成功后进入 spawn_blocking，持 persist_lock 更新开关并持久化 config.json（不碰 disk 锁）
    let persist_lock = state.persist_lock.clone();
    let result = tokio::task::spawn_blocking(move || {
        let _guard = persist_lock.lock();
        if let Some(enabled) = payload.enabled {
            affinity.set_wrap_history_on_account_switch(enabled);
        }
        let Some(ref cfg_path) = config_path else {
            tracing::error!("持久化换号历史设置失败: config_path 未配置");
            return Err((
                axum::http::StatusCode::INTERNAL_SERVER_ERROR,
                AdminErrorResponse::internal_error("持久化失败，但运行时已生效"),
            ));
        };
        let res = persist_config_field(cfg_path, |json| {
            if let Some(enabled) = payload.enabled {
                json["wrapHistoryOnAccountSwitch"] = serde_json::Value::Bool(enabled);
            }
            if let Some(cap) = payload.capacity {
                json["lastAccountCapacity"] = serde_json::json!(cap);
            }
        });
        if let Err(e) = res {
            tracing::error!("持久化换号历史设置失败: {}", e);
            return Err((
                axum::http::StatusCode::INTERNAL_SERVER_ERROR,
                AdminErrorResponse::internal_error("持久化失败，但运行时已生效"),
            ));
        }
        Ok(())
    })
    .await;

    match result {
        Ok(Ok(())) => Json(SuccessResponse::new("换号历史设置已保存")).into_response(),
        Ok(Err((status, error))) => (status, Json(error)).into_response(),
        Err(err) => {
            tracing::error!(error = %err, "更新换号历史设置后台任务异常");
            let error = AdminErrorResponse::internal_error("保存换号历史设置失败");
            (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response()
        }
    }
}

/// GET /api/admin/refusals
/// 拒答审计记录（新 → 旧，不含请求原文）
pub async fn get_refusals() -> impl IntoResponse {
    Json(serde_json::json!({
        "limit": crate::anthropic::refusal_audit::limit(),
        "entries": crate::anthropic::refusal_audit::list(),
    }))
}

/// GET /api/admin/refusals/{id}
/// 单条记录与客户端请求原文
pub async fn get_refusal(
    axum::extract::Path(id): axum::extract::Path<String>,
) -> impl IntoResponse {
    match tokio::task::spawn_blocking(move || crate::anthropic::refusal_audit::detail(&id)).await {
        Ok(Ok(Some((entry, request)))) => {
            Json(serde_json::json!({ "entry": entry, "request": request })).into_response()
        }
        Ok(Ok(None)) => axum::http::StatusCode::NOT_FOUND.into_response(),
        Ok(Err(e)) => {
            tracing::error!("读取拒答审计请求原文失败: {}", e);
            let error = AdminErrorResponse::internal_error("读取拒答记录详情失败");
            (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response()
        }
        Err(err) => {
            tracing::error!(error = %err, "读取拒答审计详情后台任务异常");
            let error = AdminErrorResponse::internal_error("读取拒答记录详情失败");
            (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response()
        }
    }
}

/// PUT /api/admin/config/refusal-audit
/// 设置拒答审计保留条数（超出部分立即删除）
pub async fn set_refusal_audit(
    State(state): State<AdminState>,
    Json(payload): Json<super::types::RefusalAuditConfig>,
) -> impl IntoResponse {
    let persist_lock = state.persist_lock.clone();
    let config_path = state.config_path.clone();
    let limit = payload.limit;
    let result = tokio::task::spawn_blocking(move || {
        let _guard = persist_lock.lock();
        crate::anthropic::refusal_audit::set_limit(limit);
        if let Some(ref cfg_path) = config_path
            && let Err(e) = persist_config_field(cfg_path, |json| {
                json["refusalAuditLimit"] = serde_json::json!(limit);
            })
        {
            tracing::error!("持久化拒答审计保留条数失败: {}", e);
            return Err(super::types::AdminErrorResponse::internal_error(
                "持久化失败，但运行时已生效",
            ));
        }
        Ok(())
    })
    .await;
    match result {
        Ok(Ok(())) => Json(SuccessResponse::new("保留条数已保存")).into_response(),
        Ok(Err(error)) => {
            (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response()
        }
        Err(err) => {
            tracing::error!(error = %err, "更新拒答审计保留条数后台任务异常");
            let error = AdminErrorResponse::internal_error("保存保留条数失败");
            (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response()
        }
    }
}

/// GET /api/admin/config/debug-logs
/// 获取 DEBUG 日志开关
pub async fn get_debug_logs() -> impl IntoResponse {
    Json(super::types::DebugLogsResponse {
        enabled: crate::logging::debug_logs_enabled(),
    })
}

/// PUT /api/admin/config/debug-logs
/// 设置 DEBUG 日志开关（全局过滤器热切换并持久化到 config.json）
pub async fn set_debug_logs(
    State(state): State<AdminState>,
    Json(payload): Json<super::types::SetDebugLogsRequest>,
) -> impl IntoResponse {
    // 热更新在锁内执行，保证内存与磁盘写入顺序一致（见 set_suggestion_mode 注释）
    let _guard = state.persist_lock.lock();
    if let Err(msg) = crate::logging::set_debug_enabled(payload.enabled) {
        tracing::error!("热切换 DEBUG 日志开关失败: {}", msg);
        let error = super::types::AdminErrorResponse::internal_error(&msg);
        return (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response();
    }
    if let Some(ref config_path) = state.config_path
        && let Err(e) = persist_debug_logs(config_path, payload.enabled)
    {
        tracing::error!("持久化 DEBUG 日志开关失败: {}", e);
        let error = super::types::AdminErrorResponse::internal_error("持久化失败，但运行时已生效");
        return (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response();
    }

    Json(SuccessResponse::new(if payload.enabled {
        "DEBUG 日志已开启（热生效，控制台 / 日志文件 / 日志页一致）"
    } else {
        "DEBUG 日志已关闭（热生效，已捕获的 DEBUG 记录保留）"
    }))
    .into_response()
}

/// 将 DEBUG 日志开关写回 config.json
fn persist_debug_logs(config_path: &std::path::Path, enabled: bool) -> anyhow::Result<()> {
    persist_config_field(config_path, |json| {
        json["debugLogs"] = serde_json::Value::Bool(enabled);
    })
}

/// GET /api/admin/config/runtime
/// 获取运行时配置（maxRpm / port / proxyUrl / writeChunkingMaxLines）
pub async fn get_runtime_config(State(state): State<AdminState>) -> impl IntoResponse {
    let max_rpm = state.service.max_rpm_per_credential();
    let max_concurrency = state.service.max_concurrency_per_credential();

    // port / proxyUrl 无运行时热值概念，读取 config.json 持久化值；
    // 文件缺失或字段缺失时回退默认值（与 Config serde default 一致）
    let (mut port, mut proxy_url, mut upstream_api) = (0u16, None, UpstreamApi::default());
    if let Some(ref config_path) = state.config_path
        && let Ok(content) = std::fs::read_to_string(config_path)
        && let Ok(json) = serde_json::from_str::<serde_json::Value>(&content)
    {
        port = json["port"].as_u64().unwrap_or(8080) as u16;
        proxy_url = json["proxyUrl"].as_str().map(str::to_string);
        upstream_api = persisted_upstream_api(&json["upstreamApi"]);
    }
    if port == 0 {
        port = 8080;
    }

    Json(super::types::RuntimeConfigResponse {
        max_rpm_per_credential: max_rpm,
        soft_rpm_per_credential: state.service.soft_rpm_per_credential(),
        soft_rpm_spill_to_lower_priority: state.service.soft_rpm_spill_to_lower_priority(),
        max_concurrency_per_credential: max_concurrency,
        port,
        proxy_url,
        write_chunking_max_lines: crate::anthropic::write_chunking_max_lines(),
        upstream_api,
    })
}

/// config.json 中的 upstreamApi：缺省为默认值；取值非法时下次启动会加载失败，这里告警并按默认展示
fn persisted_upstream_api(value: &serde_json::Value) -> UpstreamApi {
    if value.is_null() {
        return UpstreamApi::default();
    }
    serde_json::from_value(value.clone()).unwrap_or_else(|e| {
        tracing::warn!(
            "config.json 的 upstreamApi 取值非法（重启将无法加载配置）: {}",
            e
        );
        UpstreamApi::default()
    })
}

/// 校验上游代理地址：空 = 清除，或 http/https/socks5 URL（须可解析且含主机）
fn validate_proxy_url(url: &str) -> Result<(), String> {
    if url.is_empty() {
        return Ok(());
    }
    let parsed = reqwest::Url::parse(url).map_err(|_| {
        "proxyUrl 必须是有效的 URL（支持 http://、https://、socks5://，空串表示清除）".to_string()
    })?;
    if !matches!(parsed.scheme(), "http" | "https" | "socks5") || parsed.host_str().is_none() {
        return Err("proxyUrl 必须使用 http/https/socks5 协议且包含主机名".to_string());
    }
    Ok(())
}

/// PUT /api/admin/config/runtime
/// 设置运行时配置：maxRpm / writeChunkingMaxLines 热切换 + 各字段写回 config.json（port/proxyUrl/upstreamApi 重启后生效）
pub async fn set_runtime_config(
    State(state): State<AdminState>,
    Json(payload): Json<super::types::SetRuntimeConfigRequest>,
) -> impl IntoResponse {
    // 输入校验（先于任何状态修改）
    if let Some(port) = payload.port
        && port == 0
    {
        let error = super::types::AdminErrorResponse::invalid_request("port 必须在 1–65535 范围内");
        return (axum::http::StatusCode::BAD_REQUEST, Json(error)).into_response();
    }
    if let Some(ref url) = payload.proxy_url
        && let Err(msg) = validate_proxy_url(url)
    {
        let error = super::types::AdminErrorResponse::invalid_request(msg);
        return (axum::http::StatusCode::BAD_REQUEST, Json(error)).into_response();
    }

    // 持久化写回 config.json（重启后保持；persist_lock 防止与其他 PUT 并发覆盖）。
    // maxRpm 热切换同样在锁内执行，保证内存与磁盘写入顺序一致
    // （wait_for_rpm_gate 每次请求读取，即时生效）。
    let _guard = state.persist_lock.lock();
    if let Some(max_rpm) = payload.max_rpm_per_credential {
        state.service.set_max_rpm_per_credential(max_rpm);
    }
    if let Some(soft_rpm) = payload.soft_rpm_per_credential {
        state.service.set_soft_rpm_per_credential(soft_rpm);
    }
    if let Some(spill) = payload.soft_rpm_spill_to_lower_priority {
        state.service.set_soft_rpm_spill_to_lower_priority(spill);
    }
    if let Some(max_concurrency) = payload.max_concurrency_per_credential {
        state
            .service
            .set_max_concurrency_per_credential(max_concurrency);
    }
    if let Some(lines) = payload.write_chunking_max_lines {
        crate::anthropic::set_write_chunking_max_lines(lines);
    }
    if let Some(ref config_path) = state.config_path {
        let result = persist_config_field(config_path, |json| {
            if let Some(max_rpm) = payload.max_rpm_per_credential {
                json["maxRpmPerCredential"] = serde_json::json!(max_rpm);
            }
            if let Some(soft_rpm) = payload.soft_rpm_per_credential {
                json["softRpmPerCredential"] = serde_json::json!(soft_rpm);
            }
            if let Some(spill) = payload.soft_rpm_spill_to_lower_priority {
                json["softRpmSpillToLowerPriority"] = serde_json::json!(spill);
            }
            if let Some(max_concurrency) = payload.max_concurrency_per_credential {
                json["maxConcurrencyPerCredential"] = serde_json::json!(max_concurrency);
            }
            if let Some(lines) = payload.write_chunking_max_lines {
                json["writeChunkingMaxLines"] = serde_json::json!(lines);
            }
            if let Some(port) = payload.port {
                json["port"] = serde_json::json!(port);
            }
            if let Some(api) = payload.upstream_api {
                json["upstreamApi"] = serde_json::json!(api);
            }
            if let Some(ref url) = payload.proxy_url {
                if url.is_empty() {
                    if let Some(map) = json.as_object_mut() {
                        map.remove("proxyUrl");
                    }
                } else {
                    json["proxyUrl"] = serde_json::Value::String(url.clone());
                }
            }
        });
        if let Err(e) = result {
            tracing::error!("持久化运行时配置失败: {}", e);
            let error =
                super::types::AdminErrorResponse::internal_error("持久化失败，但运行时已生效");
            return (axum::http::StatusCode::INTERNAL_SERVER_ERROR, Json(error)).into_response();
        }
    }

    // 响应消息按字段区分生效方式
    let mut parts = Vec::new();
    if payload.max_rpm_per_credential.is_some() {
        parts.push("maxRpmPerCredential 已热生效");
    }
    if payload.soft_rpm_per_credential.is_some() {
        parts.push("softRpmPerCredential 已热生效");
    }
    if payload.soft_rpm_spill_to_lower_priority.is_some() {
        parts.push("softRpmSpillToLowerPriority 已热生效");
    }
    if payload.max_concurrency_per_credential.is_some() {
        parts.push("maxConcurrencyPerCredential 已热生效");
    }
    if payload.write_chunking_max_lines.is_some() {
        parts.push("writeChunkingMaxLines 已热生效（仅影响之后的新请求）");
    }
    if payload.port.is_some() {
        parts.push("port 已保存（重启后生效）");
    }
    if payload.proxy_url.is_some() {
        parts.push("proxyUrl 已保存（重启后生效）");
    }
    if payload.upstream_api.is_some() {
        parts.push("upstreamApi 已保存（重启后生效）");
    }
    Json(SuccessResponse::new(parts.join("，"))).into_response()
}

/// 将客户端 token 直通开关写回 config.json
fn persist_client_token_passthrough(
    config_path: &std::path::Path,
    enabled: bool,
) -> anyhow::Result<()> {
    persist_config_field(config_path, |json| {
        json["clientTokenPassthrough"] = serde_json::Value::Bool(enabled);
    })
}

/// config.json 通用读改写：修改字段后经临时文件 + rename 原子替换，
/// 避免进程在写入中途崩溃产生半截文件。调用方须先持有 `AdminState.persist_lock`。
fn persist_config_field(
    config_path: &std::path::Path,
    mutate: impl FnOnce(&mut serde_json::Value),
) -> anyhow::Result<()> {
    let content = std::fs::read_to_string(config_path)?;
    let mut json: serde_json::Value = serde_json::from_str(&content)?;
    mutate(&mut json);

    let output = serde_json::to_string_pretty(&json)?;
    let tmp_path = config_path.with_extension("json.tmp");

    // 临时文件创建即限制权限并继承原文件权限：默认 write() 受 umask 影响，
    // 0600 的 config.json（含 adminPsw）经替换后会扩大为 0644，泄露密码可读范围
    #[cfg(unix)]
    {
        use std::io::Write;
        use std::os::unix::fs::{OpenOptionsExt, PermissionsExt};

        let mode = std::fs::metadata(config_path)
            .map(|m| m.permissions().mode())
            .unwrap_or(0o600);
        // 崩溃可能残留 .tmp 文件，create_new 会永久失败，先清理
        let _ = std::fs::remove_file(&tmp_path);
        let mut tmp = std::fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .mode(mode & 0o777)
            .open(&tmp_path)?;
        tmp.write_all(output.as_bytes())?;
        tmp.sync_all().ok();
    }
    #[cfg(not(unix))]
    std::fs::write(&tmp_path, &output)?;

    if let Err(e) = std::fs::rename(&tmp_path, config_path) {
        let _ = std::fs::remove_file(&tmp_path);
        // config.json 是单文件挂载点（Docker bind mount / 平台配置文件挂载）时，
        // rename 覆盖会返回 EBUSY（Resource busy, os error 16）。降级为原地写入：
        // 非原子，但保留 inode 与权限，且比持久化失败更可取。
        if crate::common::fs::is_replace_blocked(&e) {
            tracing::warn!(
                "rename 覆盖 {} 失败（{}），降级为原地写入",
                config_path.display(),
                e
            );
            crate::common::fs::write_in_place(config_path, output.as_bytes())?;
            return Ok(());
        }
        return Err(e.into());
    }
    Ok(())
}

/// 将修改后的密钥写回 config.json
fn persist_auth_keys(
    config_path: &std::path::Path,
    new_admin_psw: &Option<String>,
) -> anyhow::Result<()> {
    persist_config_field(config_path, |json| {
        if let Some(key) = new_admin_psw {
            json["adminPsw"] = serde_json::Value::String(key.clone());
            if let Some(map) = json.as_object_mut() {
                map.remove("adminApiKey");
            }
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    /// 每个测试用独立子目录，避免并行测试共享同一 temp 目录互删
    fn temp_config_dir(tag: &str) -> std::path::PathBuf {
        std::env::temp_dir().join(format!("kiro-admin-test-{}-{}", tag, std::process::id()))
    }

    #[test]
    fn test_persist_suggestion_mode_roundtrip() {
        let dir = temp_config_dir("sugg");
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("config.json");
        std::fs::write(&path, r#"{"host":"127.0.0.1","port":8080}"#).unwrap();

        persist_suggestion_mode(&path, true).unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(json["forwardSuggestionMode"], serde_json::Value::Bool(true));
        // 原有字段不被破坏
        assert_eq!(json["host"], "127.0.0.1");

        persist_suggestion_mode(&path, false).unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(
            json["forwardSuggestionMode"],
            serde_json::Value::Bool(false)
        );

        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_persist_client_token_passthrough_roundtrip() {
        let dir = temp_config_dir("ctp");
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("config.json");
        std::fs::write(&path, r#"{"host":"127.0.0.1"}"#).unwrap();

        persist_client_token_passthrough(&path, true).unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(
            json["clientTokenPassthrough"],
            serde_json::Value::Bool(true)
        );
        assert_eq!(json["host"], "127.0.0.1");

        persist_client_token_passthrough(&path, false).unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(
            json["clientTokenPassthrough"],
            serde_json::Value::Bool(false)
        );

        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_persisted_upstream_api() {
        assert_eq!(
            persisted_upstream_api(&serde_json::Value::Null),
            UpstreamApi::CreateResponse
        );
        assert_eq!(
            persisted_upstream_api(&serde_json::json!("generateAssistantResponse")),
            UpstreamApi::GenerateAssistantResponse
        );
        assert_eq!(
            persisted_upstream_api(&serde_json::json!("bogus")),
            UpstreamApi::CreateResponse
        );

        // 写回的取值能被 Config 重新加载
        let mut json = serde_json::json!({});
        json["upstreamApi"] = serde_json::json!(UpstreamApi::GenerateAssistantResponse);
        let config: crate::model::config::Config = serde_json::from_value(json).unwrap();
        assert_eq!(config.upstream_api, UpstreamApi::GenerateAssistantResponse);
    }

    #[test]
    fn test_persist_dump_kiro_body_roundtrip() {
        let dir = temp_config_dir("dkb");
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("config.json");
        std::fs::write(&path, r#"{"host":"127.0.0.1"}"#).unwrap();

        persist_dump_kiro_body(&path, true).unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(json["dumpKiroBody"], serde_json::Value::Bool(true));
        assert_eq!(json["host"], "127.0.0.1");

        persist_dump_kiro_body(&path, false).unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(json["dumpKiroBody"], serde_json::Value::Bool(false));

        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_persist_thinking_as_text_roundtrip() {
        let dir = temp_config_dir("tat");
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("config.json");
        std::fs::write(&path, r#"{"host":"127.0.0.1"}"#).unwrap();

        persist_thinking_as_text(&path, true).unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(json["thinkingAsText"], serde_json::Value::Bool(true));
        assert_eq!(json["host"], "127.0.0.1");

        persist_thinking_as_text(&path, false).unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(json["thinkingAsText"], serde_json::Value::Bool(false));

        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_persist_debug_logs_roundtrip() {
        let dir = temp_config_dir("dbg");
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("config.json");
        std::fs::write(&path, r#"{"host":"127.0.0.1"}"#).unwrap();

        persist_debug_logs(&path, true).unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(json["debugLogs"], serde_json::Value::Bool(true));
        assert_eq!(json["host"], "127.0.0.1");

        persist_debug_logs(&path, false).unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(json["debugLogs"], serde_json::Value::Bool(false));

        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_persist_replaces_tmp_file_atomically() {
        let dir = temp_config_dir("tmp");
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("config.json");
        std::fs::write(&path, r#"{"a":1}"#).unwrap();

        persist_config_field(&path, |json| {
            json["a"] = serde_json::json!(2);
        })
        .unwrap();

        // 原子替换后临时文件应不存在，目标文件内容为新值
        assert!(!path.with_extension("json.tmp").exists());
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(json["a"], serde_json::json!(2));

        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_validate_proxy_url() {
        assert!(validate_proxy_url("").is_ok());
        assert!(validate_proxy_url("http://127.0.0.1:10089").is_ok());
        assert!(validate_proxy_url("https://proxy.example.com").is_ok());
        assert!(validate_proxy_url("socks5://127.0.0.1:1080").is_ok());
        assert!(validate_proxy_url("ftp://x").is_err());
        assert!(validate_proxy_url("127.0.0.1:1080").is_err());
        // 非法端口 / 缺主机 / 空主机均应拒绝（前缀校验无法覆盖的形态）
        assert!(validate_proxy_url("http://proxy.example.com:abc").is_err());
        assert!(validate_proxy_url("http://").is_err());
        assert!(validate_proxy_url("socks5://:1080").is_err());
    }

    #[cfg(unix)]
    #[test]
    fn test_persist_preserves_file_permissions() {
        use std::os::unix::fs::PermissionsExt;

        let dir = temp_config_dir("perm");
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("config.json");
        std::fs::write(&path, r#"{"a":1}"#).unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o600)).unwrap();

        persist_config_field(&path, |json| {
            json["a"] = serde_json::json!(2);
        })
        .unwrap();

        let mode = std::fs::metadata(&path).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode, 0o600, "替换后应保留原文件权限，不得因 umask 扩大");

        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_persist_runtime_config_roundtrip() {
        let dir = temp_config_dir("runtime");
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("config.json");
        std::fs::write(
            &path,
            r#"{"host":"127.0.0.1","port":5678,"proxyUrl":"http://127.0.0.1:10089"}"#,
        )
        .unwrap();

        // 修改 maxRpm + port
        persist_config_field(&path, |json| {
            json["maxRpmPerCredential"] = serde_json::json!(16);
            json["port"] = serde_json::json!(9090);
        })
        .unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(json["maxRpmPerCredential"], serde_json::json!(16));
        assert_eq!(json["port"], serde_json::json!(9090));
        // 未触及的 proxyUrl 保持不变
        assert_eq!(json["proxyUrl"], "http://127.0.0.1:10089");

        // 清除 proxyUrl（空串语义）
        persist_config_field(&path, |json| {
            if let Some(map) = json.as_object_mut() {
                map.remove("proxyUrl");
            }
        })
        .unwrap();
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert!(json.get("proxyUrl").is_none());
        assert_eq!(json["port"], serde_json::json!(9090));

        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_get_runtime_config_fallback_defaults() {
        // config.json 缺失字段时 GET 的兜底逻辑与 serde default 一致：
        // port 缺失 → 8080，proxyUrl 缺失 → None
        let json: serde_json::Value = serde_json::from_str(r#"{"host":"127.0.0.1"}"#).unwrap();
        let port = json["port"].as_u64().unwrap_or(8080) as u16;
        let proxy_url = json["proxyUrl"].as_str().map(str::to_string);
        assert_eq!(port, 8080);
        assert_eq!(proxy_url, None);
    }

    #[tokio::test]
    async fn test_set_hammer_mode_handler_validation_and_updates() {
        let tm = std::sync::Arc::new(
            crate::kiro::token_manager::MultiTokenManager::new(
                crate::model::config::Config::default(),
                vec![],
                None,
                None,
                false,
            )
            .unwrap(),
        );
        let service = super::super::service::AdminService::new(tm);
        let state = AdminState::new(
            std::sync::Arc::new(parking_lot::RwLock::new("secret".to_string())),
            service,
        );

        // 两个字段均缺省：400
        let resp = set_hammer_mode(
            State(state.clone()),
            Json(SetHammerModeRequest {
                enabled: None,
                switch_after_secs: None,
            }),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::BAD_REQUEST);

        // 秒数越界：400
        for invalid in [0, MAX_HAMMER_SWITCH_SECS + 1] {
            let resp = set_hammer_mode(
                State(state.clone()),
                Json(SetHammerModeRequest {
                    enabled: None,
                    switch_after_secs: Some(invalid),
                }),
            )
            .await
            .into_response();
            assert_eq!(resp.status(), axum::http::StatusCode::BAD_REQUEST);
        }

        // 正常开启并调整切号秒数：200，且反映在凭据快照中
        let resp = set_hammer_mode(
            State(state.clone()),
            Json(SetHammerModeRequest {
                enabled: Some(true),
                switch_after_secs: Some(25),
            }),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::OK);
        let status = state.service.get_all_credentials();
        assert!(status.hammer_mode.enabled);
        assert_eq!(status.hammer_mode.switch_after_secs, 25);

        // 单独关闭：保留秒数
        let resp = set_hammer_mode(
            State(state.clone()),
            Json(SetHammerModeRequest {
                enabled: Some(false),
                switch_after_secs: None,
            }),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::OK);
        let status = state.service.get_all_credentials();
        assert!(!status.hammer_mode.enabled);
        assert_eq!(status.hammer_mode.switch_after_secs, 25);
    }

    fn make_wrap_history_admin_state(
        affinity: Option<std::sync::Arc<crate::kiro::affinity::Affinity>>,
        config_path: Option<std::path::PathBuf>,
    ) -> AdminState {
        let tm = std::sync::Arc::new(
            crate::kiro::token_manager::MultiTokenManager::new(
                crate::model::config::Config::default(),
                vec![],
                None,
                None,
                false,
            )
            .unwrap(),
        );
        let service = super::super::service::AdminService::new(tm);
        let mut state = AdminState::new(
            std::sync::Arc::new(parking_lot::RwLock::new("secret".to_string())),
            service,
        );
        if let Some(aff) = affinity {
            state = state.with_affinity(aff);
        }
        if let Some(path) = config_path {
            state = state.with_config_path(path);
        }
        state
    }

    async fn response_json(resp: axum::response::Response) -> serde_json::Value {
        let bytes = axum::body::to_bytes(resp.into_body(), usize::MAX)
            .await
            .unwrap();
        serde_json::from_slice(&bytes).unwrap()
    }

    #[tokio::test]
    async fn wrap_history_admin_roundtrip() {
        // 未注入 affinity：GET / PUT 均返回 503
        let no_aff_state = make_wrap_history_admin_state(None, None);
        let resp = get_wrap_history(State(no_aff_state.clone()))
            .await
            .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::SERVICE_UNAVAILABLE);
        let resp = set_wrap_history(
            State(no_aff_state),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: Some(true),
                capacity: None,
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::SERVICE_UNAVAILABLE);

        let dir = temp_config_dir("wrap-roundtrip");
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let cfg_path = dir.join("config.json");
        std::fs::write(&cfg_path, r#"{"host":"127.0.0.1","port":8080}"#).unwrap();
        let ring_path = dir.join(crate::kiro::affinity::COMPLETION_FILE);
        let affinity = std::sync::Arc::new(crate::kiro::affinity::Affinity::new());
        affinity.init_completion_ring(ring_path, 16).await;
        let state = make_wrap_history_admin_state(Some(affinity.clone()), Some(cfg_path.clone()));

        // GET 默认值
        let resp = get_wrap_history(State(state.clone())).await.into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::OK);
        let body = response_json(resp).await;
        assert_eq!(body["enabled"], false);
        assert_eq!(body["capacity"], 16);
        assert_eq!(body["entryCount"], 0);

        // 校验失败：两项均未提供 / 非法容量 / JSON 解码失败 -> 400
        let resp = set_wrap_history(
            State(state.clone()),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: None,
                capacity: None,
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::BAD_REQUEST);

        for invalid_cap in [0usize, usize::MAX] {
            let resp = set_wrap_history(
                State(state.clone()),
                Ok(Json(super::super::types::SetWrapHistoryRequest {
                    enabled: Some(true),
                    capacity: Some(invalid_cap),
                })),
            )
            .await
            .into_response();
            assert_eq!(resp.status(), axum::http::StatusCode::BAD_REQUEST);
            // 参数校验失败不得改一半（enabled 仍为 false）
            assert!(!affinity.wrap_history_on_account_switch());
        }

        let bad_req = axum::http::Request::builder()
            .header(axum::http::header::CONTENT_TYPE, "application/json")
            .body(axum::body::Body::from(r#"{"capacity":"oops"}"#))
            .unwrap();
        let rejected = <Json<super::super::types::SetWrapHistoryRequest> as axum::extract::FromRequest<()>>::from_request(bad_req, &()).await;
        assert!(rejected.is_err());
        let resp = set_wrap_history(State(state.clone()), rejected)
            .await
            .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::BAD_REQUEST);

        // 单独开开关
        let resp = set_wrap_history(
            State(state.clone()),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: Some(true),
                capacity: None,
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::OK);
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&cfg_path).unwrap()).unwrap();
        assert_eq!(json["wrapHistoryOnAccountSwitch"], true);
        assert!(json.get("lastAccountCapacity").is_none());
        assert_eq!(json["host"], "127.0.0.1");
        assert_eq!(json["port"], 8080);

        // 单独调大容量
        let resp = set_wrap_history(
            State(state.clone()),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: None,
                capacity: Some(32),
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::OK);
        let resp = get_wrap_history(State(state.clone())).await.into_response();
        let body = response_json(resp).await;
        assert_eq!(body["enabled"], true);
        assert_eq!(body["capacity"], 32);
        let json: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&cfg_path).unwrap()).unwrap();
        assert_eq!(json["wrapHistoryOnAccountSwitch"], true);
        assert_eq!(json["lastAccountCapacity"], 32);

        // 同时更新开关和容量
        let resp = set_wrap_history(
            State(state.clone()),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: Some(false),
                capacity: Some(12),
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::OK);
        let resp = get_wrap_history(State(state.clone())).await.into_response();
        let body = response_json(resp).await;
        assert_eq!(body["enabled"], false);
        assert_eq!(body["capacity"], 12);
        let reloaded = crate::model::config::Config::load(&cfg_path).unwrap();
        assert!(!reloaded.wrap_history_on_account_switch);
        assert_eq!(reloaded.last_account_capacity, 12);
        assert_eq!(reloaded.port, 8080);

        std::fs::remove_dir_all(&dir).ok();
    }

    #[tokio::test]
    async fn wrap_history_admin_resize() {
        let dir = temp_config_dir("wrap-resize");
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let cfg_path = dir.join("config.json");
        std::fs::write(&cfg_path, r#"{"host":"127.0.0.1","port":8080}"#).unwrap();
        let ring_path = dir.join(crate::kiro::affinity::COMPLETION_FILE);
        let affinity = std::sync::Arc::new(crate::kiro::affinity::Affinity::new());
        affinity.init_completion_ring(ring_path.clone(), 5).await;

        let boundary_conv3 = crate::kiro::affinity::WrapBoundary {
            wrap_count: 4,
            prefix_hash: 0x0000_0000_0000_0000,
        };
        let boundary_conv0 = crate::kiro::affinity::WrapBoundary {
            wrap_count: 6,
            prefix_hash: 0xCAFE_BABE_1234_5678,
        };
        // 写入 4 条不同会话记录（含 1 个重复会话换号，共 5 条物理记录、4 个去重会话）
        let convs: Vec<String> = (0..4).map(|_| uuid::Uuid::new_v4().to_string()).collect();
        for (idx, c) in convs.iter().enumerate() {
            let boundary = if idx == 3 { Some(boundary_conv3) } else { None };
            affinity.on_completed(
                &crate::kiro::affinity::RouteKeys {
                    conversation: c.clone(),
                    prefix_family: None,
                },
                idx as u64 + 1,
                boundary,
            );
        }
        // 让 convs[0] 换号并带边界，变成最新记录
        affinity.on_completed(
            &crate::kiro::affinity::RouteKeys {
                conversation: convs[0].clone(),
                prefix_family: None,
            },
            99,
            Some(boundary_conv0),
        );
        let state = make_wrap_history_admin_state(Some(affinity.clone()), Some(cfg_path.clone()));

        let resp = get_wrap_history(State(state.clone())).await.into_response();
        let body = response_json(resp).await;
        assert_eq!(body["capacity"], 5);
        assert_eq!(body["entryCount"], 4);

        // 缩容被同名目录阻断：返回 500，不改开关、不改内存容量、不写配置
        let blocker = dir.join(format!("{}.tmp", crate::kiro::affinity::COMPLETION_FILE));
        std::fs::create_dir(&blocker).unwrap();
        let resp = set_wrap_history(
            State(state.clone()),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: Some(true),
                capacity: Some(2),
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::INTERNAL_SERVER_ERROR);
        assert!(!affinity.wrap_history_on_account_switch());
        assert_eq!(affinity.completion_status(), (5, 4));
        let cfg_raw: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&cfg_path).unwrap()).unwrap();
        assert!(cfg_raw.get("wrapHistoryOnAccountSwitch").is_none());
        assert!(cfg_raw.get("lastAccountCapacity").is_none());
        std::fs::remove_dir(&blocker).unwrap();

        // 解除阻断后缩容到 2：仅保留最新 2 条记录（convs[3] 和 convs[0]=99）
        let resp = set_wrap_history(
            State(state.clone()),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: Some(true),
                capacity: Some(2),
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::OK);
        let resp = get_wrap_history(State(state.clone())).await.into_response();
        let body = response_json(resp).await;
        assert_eq!(body["enabled"], true);
        assert_eq!(body["capacity"], 2);
        assert_eq!(body["entryCount"], 2);
        assert_eq!(
            affinity.last_completed(&convs[0]),
            Some(crate::kiro::affinity::CompletedState {
                account: 99,
                boundary: Some(boundary_conv0),
            })
        );
        assert_eq!(
            affinity.last_completed(&convs[3]),
            Some(crate::kiro::affinity::CompletedState {
                account: 4,
                boundary: Some(boundary_conv3),
            })
        );
        assert_eq!(affinity.last_completed(&convs[1]), None);
        assert_eq!(affinity.last_completed(&convs[2]), None);
        assert_eq!(
            std::fs::metadata(&ring_path).unwrap().len(),
            (2 * crate::kiro::affinity::SLOT_BYTES) as u64
        );

        // 重开文件后可查完整账号与边界
        let reopened = crate::kiro::affinity::Affinity::new();
        reopened.init_completion_ring(ring_path.clone(), 2).await;
        assert_eq!(
            reopened.last_completed(&convs[0]),
            Some(crate::kiro::affinity::CompletedState {
                account: 99,
                boundary: Some(boundary_conv0),
            })
        );
        assert_eq!(
            reopened.last_completed(&convs[3]),
            Some(crate::kiro::affinity::CompletedState {
                account: 4,
                boundary: Some(boundary_conv3),
            })
        );

        // 调大容量：原文件字节不动
        let bytes_before_grow = std::fs::read(&ring_path).unwrap();
        let resp = set_wrap_history(
            State(state.clone()),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: None,
                capacity: Some(6),
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::OK);
        assert_eq!(std::fs::read(&ring_path).unwrap(), bytes_before_grow);

        std::fs::remove_dir_all(&dir).ok();
    }

    #[tokio::test]
    async fn wrap_history_persist_failure() {
        let dir = temp_config_dir("wrap-persist-fail");
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let cfg_path = dir.join("config.json");
        // 配置文件初始缺失，但环形文件已初始化在同目录
        let ring_path = dir.join(crate::kiro::affinity::COMPLETION_FILE);
        let affinity = std::sync::Arc::new(crate::kiro::affinity::Affinity::new());
        affinity.init_completion_ring(ring_path.clone(), 8).await;
        for idx in 0..5u64 {
            affinity.on_completed(
                &crate::kiro::affinity::RouteKeys {
                    conversation: uuid::Uuid::new_v4().to_string(),
                    prefix_family: None,
                },
                idx + 1,
                Some(crate::kiro::affinity::WrapBoundary {
                    wrap_count: idx as u32 + 1,
                    prefix_hash: idx * 31,
                }),
            );
        }
        let state = make_wrap_history_admin_state(Some(affinity.clone()), Some(cfg_path.clone()));

        // 整理成功但 config.json 缺失：返回 500 提示运行时已生效，GET 已反映新值
        let resp = set_wrap_history(
            State(state.clone()),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: Some(true),
                capacity: Some(3),
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::INTERNAL_SERVER_ERROR);
        let err_body = response_json(resp).await;
        assert_eq!(err_body["error"]["message"], "持久化失败，但运行时已生效");
        assert_eq!(
            std::fs::metadata(&ring_path).unwrap().len(),
            (3 * crate::kiro::affinity::SLOT_BYTES) as u64
        );
        let resp = get_wrap_history(State(state.clone())).await.into_response();
        let body = response_json(resp).await;
        assert_eq!(body["enabled"], true);
        assert_eq!(body["capacity"], 3);
        assert_eq!(body["entryCount"], 3);

        // 恢复配置文件后重提相同值：不重复整理文件，直接补写 config.json 成功
        std::fs::write(&cfg_path, r#"{"host":"127.0.0.1"}"#).unwrap();
        let ring_bytes = std::fs::read(&ring_path).unwrap();
        let resp = set_wrap_history(
            State(state.clone()),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: Some(true),
                capacity: Some(3),
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::OK);
        assert_eq!(std::fs::read(&ring_path).unwrap(), ring_bytes);
        let cfg: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(&cfg_path).unwrap()).unwrap();
        assert_eq!(cfg["wrapHistoryOnAccountSwitch"], true);
        assert_eq!(cfg["lastAccountCapacity"], 3);
        assert_eq!(cfg["host"], "127.0.0.1");

        // config_path 为 None 时：更新运行时状态后返回 500，不得假报 200 已保存
        let no_cfg_state = make_wrap_history_admin_state(Some(affinity.clone()), None);
        let resp = set_wrap_history(
            State(no_cfg_state),
            Ok(Json(super::super::types::SetWrapHistoryRequest {
                enabled: Some(false),
                capacity: None,
            })),
        )
        .await
        .into_response();
        assert_eq!(resp.status(), axum::http::StatusCode::INTERNAL_SERVER_ERROR);
        let err_body = response_json(resp).await;
        assert_eq!(err_body["error"]["message"], "持久化失败，但运行时已生效");
        assert!(!affinity.wrap_history_on_account_switch());

        std::fs::remove_dir_all(&dir).ok();
    }
}

/// 单批次最多允许查询的 IP 数量
const MAX_GEO_BATCH_IPS: usize = 200;

/// GET /api/admin/geo/batch?ips=ip1,ip2,...
/// 批量查询 IP 归属地
pub async fn get_geo_batch(
    State(state): State<AdminState>,
    axum::extract::Query(params): axum::extract::Query<std::collections::HashMap<String, String>>,
) -> impl IntoResponse {
    let Some(resolver) = &state.geo_resolver else {
        let error = super::types::AdminErrorResponse::internal_error("归属地解析未启用");
        return (axum::http::StatusCode::SERVICE_UNAVAILABLE, Json(error)).into_response();
    };
    let ips: Vec<&str> = params
        .get("ips")
        .map(|v| v.split(',').filter(|s| !s.is_empty()).collect())
        .unwrap_or_default();
    if ips.len() > MAX_GEO_BATCH_IPS {
        let error = super::types::AdminErrorResponse::invalid_request(format!(
            "单批次最多查询 {MAX_GEO_BATCH_IPS} 个 IP"
        ));
        return (axum::http::StatusCode::BAD_REQUEST, Json(error)).into_response();
    }
    let result: std::collections::HashMap<String, Option<crate::model::geo::GeoInfo>> = ips
        .into_iter()
        .map(|ip| (ip.to_string(), resolver.resolve(ip)))
        .collect();
    Json(result).into_response()
}
