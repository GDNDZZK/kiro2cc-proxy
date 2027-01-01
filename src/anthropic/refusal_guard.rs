//! 拒答会话拦截
//!
//! 会话被上游拒答（stopReason=content_filtered）后，客户端往往带着同一段历史反复重发，
//! 累积的拒答可能让账号被上游限制。开启后，同一会话里仍包含被拒内容的后续请求在本地
//! 直接应答，不再发往上游。
//!
//! 判定按「会话 + 被拒请求中的用户消息前缀」。会话取客户端给出的会话 ID；没给时按
//! API Key 与首条消息归组（不看 system 与工具，它们可能逐次变化）。
//! 记录存在 `refusal_audit`（与审计日志同一份，重启后仍生效）。客户端压缩、回退或改写掉被拒内容后
//! 前缀不再匹配，请求照常放行。

use std::sync::atomic::{AtomicU8, Ordering};

use axum::http::{StatusCode, header};
use axum::response::{IntoResponse, Json, Response};
use bytes::Bytes;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

use super::refusal_audit;
use super::stream::{SseEvent, context_window_for_model};
use super::types::{ErrorResponse, Message, Metadata};

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum RefusalGuardMode {
    /// 不拦截
    #[default]
    Off,
    /// 返回 403 permission_error（附上游原文）
    Block,
    /// 返回正常响应：正文为 `⚠️ <上游原文>`，usage 报满上下文以促使客户端压缩
    Reply,
}

impl std::str::FromStr for RefusalGuardMode {
    type Err = ();

    fn from_str(s: &str) -> Result<Self, ()> {
        match s {
            "off" => Ok(Self::Off),
            "block" => Ok(Self::Block),
            "reply" => Ok(Self::Reply),
            _ => Err(()),
        }
    }
}

static MODE: AtomicU8 = AtomicU8::new(0);

pub fn set_refusal_guard_mode(mode: RefusalGuardMode) {
    MODE.store(mode as u8, Ordering::Relaxed);
}

pub fn refusal_guard_mode() -> RefusalGuardMode {
    match MODE.load(Ordering::Relaxed) {
        1 => RefusalGuardMode::Block,
        2 => RefusalGuardMode::Reply,
        _ => RefusalGuardMode::Off,
    }
}

/// 一次请求的会话指纹：发往上游前查拦截，被拒答后登记
#[derive(Debug)]
pub(crate) struct SessionTicket {
    session: String,
    /// 仅存用户消息的摘要（顺序与请求一致；长度即用户消息条数）
    user_digests: Vec<[u8; 32]>,
    api_key_id: Option<u32>,
    model: String,
    /// 客户端请求原文（审计用；Bytes 克隆不复制内容）
    body: Bytes,
}

impl SessionTicket {
    /// 拦截与审计都关闭时返回 None，不做任何计算
    pub(crate) fn new(
        conversation_id: &str,
        metadata: Option<&Metadata>,
        api_key_id: Option<u32>,
        messages: &[Message],
        model: &str,
        body: &Bytes,
    ) -> Option<Self> {
        if refusal_guard_mode() == RefusalGuardMode::Off && refusal_audit::limit() == 0 {
            return None;
        }
        let has_session = metadata
            .and_then(|m| m.user_id.as_deref())
            .is_some_and(|id| !id.trim().is_empty());
        let mut ticket = Self::build(has_session.then_some(conversation_id), api_key_id, messages);
        ticket.model = model.to_string();
        ticket.body = body.clone();
        Some(ticket)
    }

    fn build(session_id: Option<&str>, api_key_id: Option<u32>, messages: &[Message]) -> Self {
        let user_digests: Vec<[u8; 32]> = messages
            .iter()
            .filter(|m| m.role == "user")
            .map(|m| {
                let mut content = m.content.clone();
                strip_cache_control(&mut content);
                Sha256::digest(content.to_string().as_bytes()).into()
            })
            .collect();
        let session = session_id.map_or_else(
            || {
                let first = user_digests.first().copied().unwrap_or_default();
                format!("content:{api_key_id:?}:{:x}", Sha256::digest(first))
            },
            str::to_string,
        );
        Self {
            session,
            user_digests,
            api_key_id,
            model: String::new(),
            body: Bytes::new(),
        }
    }

    /// 前 `count` 条用户消息的摘要
    fn digest_of_prefix(&self, count: usize) -> String {
        let mut hasher = Sha256::new();
        for digest in &self.user_digests[..count] {
            hasher.update(digest);
        }
        format!("{:x}", hasher.finalize())
    }

    /// 登记一次拒答
    pub(crate) fn record(&self, message: &str, credential_id: u64) {
        let count = self.user_digests.len();
        refusal_audit::record(
            refusal_audit::NewRefusal {
                model: &self.model,
                session: &self.session,
                api_key_id: self.api_key_id,
                credential_id,
                message_count: count,
                digest: &self.digest_of_prefix(count),
                reason: message,
            },
            self.body.clone(),
        );
    }

    /// 本请求仍带着被拒内容时返回上游原文，并记一次拦截
    fn refused_message(&self) -> Option<String> {
        refusal_audit::intercept(&self.session, |count, digest| {
            self.user_digests.len() >= count && self.digest_of_prefix(count) == digest
        })
    }

    /// 需要拦截时返回本地应答
    pub(crate) fn intercept(&self, model: &str, stream: bool, compact: bool) -> Option<Response> {
        let mode = refusal_guard_mode();
        if mode == RefusalGuardMode::Off {
            return None;
        }
        let message = self.refused_message()?;
        tracing::warn!(
            session = %self.session,
            ?mode,
            "会话此前被上游拒答，本地拦截（不发往上游）"
        );
        Some(match mode {
            RefusalGuardMode::Reply => {
                // 压缩请求的用量不报满，避免客户端压缩完立刻再次压缩
                let input_tokens = if compact {
                    0
                } else {
                    context_window_for_model(model)
                };
                reply(model, &message, input_tokens, stream)
            }
            _ => (
                StatusCode::FORBIDDEN,
                Json(ErrorResponse::new("permission_error", message)),
            )
                .into_response(),
        })
    }
}

/// 客户端会在历史消息上挪动 cache_control 标记，不参与比较
fn strip_cache_control(value: &mut Value) {
    match value {
        Value::Object(map) => {
            map.remove("cache_control");
            map.values_mut().for_each(strip_cache_control);
        }
        Value::Array(items) => items.iter_mut().for_each(strip_cache_control),
        _ => {}
    }
}

fn reply(model: &str, message: &str, input_tokens: i32, stream: bool) -> Response {
    let text = format!("⚠️ {message}");
    let id = format!("msg_refusal_{}", uuid::Uuid::new_v4().simple());
    let usage = json!({
        "input_tokens": input_tokens,
        "output_tokens": 1,
        "cache_creation_input_tokens": 0,
        "cache_read_input_tokens": 0
    });
    if !stream {
        return Json(json!({
            "id": id,
            "type": "message",
            "role": "assistant",
            "content": [{ "type": "text", "text": text }],
            "model": model,
            "stop_reason": "end_turn",
            "stop_sequence": null,
            "usage": usage
        }))
        .into_response();
    }

    let events = [
        SseEvent::new(
            "message_start",
            json!({
                "type": "message_start",
                "message": {
                    "id": id, "type": "message", "role": "assistant", "content": [],
                    "model": model, "stop_reason": null, "stop_sequence": null,
                    "usage": usage
                }
            }),
        ),
        SseEvent::new(
            "content_block_start",
            json!({"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}}),
        ),
        SseEvent::new(
            "content_block_delta",
            json!({"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": text}}),
        ),
        SseEvent::new(
            "content_block_stop",
            json!({"type": "content_block_stop", "index": 0}),
        ),
        SseEvent::new(
            "message_delta",
            json!({
                "type": "message_delta",
                "delta": {"stop_reason": "end_turn", "stop_sequence": null},
                "usage": usage
            }),
        ),
        SseEvent::new("message_stop", json!({"type": "message_stop"})),
    ];
    let body: String = events.iter().map(SseEvent::to_sse_string).collect();
    (
        [
            (header::CONTENT_TYPE, "text/event-stream"),
            (header::CACHE_CONTROL, "no-cache"),
        ],
        body,
    )
        .into_response()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn msg(role: &str, content: Value) -> Message {
        serde_json::from_value(json!({"role": role, "content": content})).unwrap()
    }

    fn refused(id: &str, messages: &[Message]) -> Option<String> {
        SessionTicket::build(Some(id), None, messages).refused_message()
    }

    #[test]
    fn intercepts_only_requests_that_still_carry_refused_content() {
        let first = msg("user", json!("hi"));
        let bad = msg(
            "user",
            json!([{"type": "text", "text": "bad", "cache_control": {"type": "ephemeral"}}]),
        );
        let history = vec![first.clone(), msg("assistant", json!("ok")), bad];
        SessionTicket::build(Some("s1"), None, &history).record("nope", 1);

        // 缓存标记挪走、后面追加新消息：仍拦截
        let mut next = history.clone();
        next[2] = msg("user", json!([{"type": "text", "text": "bad"}]));
        next.push(msg("user", json!("again")));
        assert_eq!(refused("s1", &next).as_deref(), Some("nope"));

        // 末尾追加 assistant prefill 或插入/改动非 user（如 inline system / assistant）消息：仍拦截
        let mut with_prefill = history.clone();
        with_prefill.push(msg("assistant", json!("Sure, here is")));
        assert_eq!(refused("s1", &with_prefill).as_deref(), Some("nope"));
        let with_inline_system = vec![
            msg("system", json!("inline instruction")),
            first.clone(),
            msg("assistant", json!("different reply")),
            msg("system", json!("another reminder")),
            msg("user", json!([{"type": "text", "text": "bad"}])),
        ];
        assert_eq!(refused("s1", &with_inline_system).as_deref(), Some("nope"));

        // 压缩后历史变短、回退改写、另一个会话：放行
        assert_eq!(refused("s1", std::slice::from_ref(&first)), None);
        let mut edited = history.clone();
        edited[2] = msg("user", json!("rephrased"));
        assert_eq!(refused("s1", &edited), None);
        assert_eq!(refused("s2", &history), None);
    }

    #[test]
    fn requests_without_session_id_are_grouped_by_key_and_content() {
        let no_id = |key, messages: &[Message]| SessionTicket::build(None, key, messages);
        let a = vec![msg("user", json!("same opening")), msg("user", json!("a"))];
        let b = vec![msg("user", json!("same opening")), msg("user", json!("b"))];
        no_id(Some(1), &a).record("no a", 1);
        no_id(Some(1), &b).record("no b", 1);

        // 开头相同的两个会话互不覆盖
        assert_eq!(
            no_id(Some(1), &a).refused_message().as_deref(),
            Some("no a")
        );
        assert_eq!(
            no_id(Some(1), &b).refused_message().as_deref(),
            Some("no b")
        );
        // 别的 API Key 不受影响
        assert_eq!(no_id(Some(2), &a).refused_message(), None);
    }

    #[tokio::test]
    async fn reply_carries_warning_and_full_context_usage() {
        let resp = reply("claude-sonnet-5.6", "nope", 1_000_000, true);
        let bytes = axum::body::to_bytes(resp.into_body(), usize::MAX)
            .await
            .unwrap();
        let body = String::from_utf8(bytes.to_vec()).unwrap();
        assert!(body.contains("⚠️ nope"));
        assert!(body.contains("\"input_tokens\":1000000"));
    }
}
