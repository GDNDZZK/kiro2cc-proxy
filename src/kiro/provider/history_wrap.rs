//! 换号续写时将历史消息折叠为纯文本的纯转换（支持持久截断边界）。
//!
//! - `Switch`（换号）：把系统提示配对之后的全部非系统历史渲染为 `<history>...</history>` 文本，
//!   剥离历史推理明文/签名和历史图片二进制；若本轮 `currentMessage` 携带 `toolResults`，按历史
//!   `toolUses` 映射的工具名文本化后前置到本轮正文，保留本轮图片与工具定义。
//! - `Carry`（同号有边界）：校验前 `N` 条非系统历史指纹、角色形态及工具配对后，仅重建前 `N` 条为文本，
//!   保留其后本号多轮结构（含推理签名、图片与工具调用）；跨边界落入首个保留 `user` 的 `toolResults`
//!   按同一规则文本化前置。
//! - `Reanchor`（同号失配）：长度不足、前缀变化、角色错位或工具配对不安全时，按本次原体全量重包。

use std::collections::{HashMap, HashSet};

use sha2::{Digest, Sha256};

use crate::kiro::affinity::{RouteKeys, WrapBoundary};
use crate::kiro::model::requests::conversation::{
    HistoryAssistantMessage, Message, UserInputMessage, UserInputMessageContext,
};
use crate::kiro::model::requests::kiro::KiroRequest;
use crate::kiro::model::requests::tool::ToolResult;

use super::core::KiroProvider;

/// 转换失败时的固定脱敏文案（不含请求正文或 serde 细节）
pub(super) const WRAP_ERROR_MSG: &str = "failed to wrap conversation history for account switch";
/// converter 在仅含 tool_result 的 user 消息中写入的占位文本
const USER_TOOL_RESULT_PLACEHOLDER: &str = "(tool result above)";
/// 前缀指纹哈希域分隔符（版本化，防止与其它用途碰撞）
const PREFIX_HASH_DOMAIN: &[u8] = b"kiro-wrap-prefix:v2\0";

/// 包裹请求意图（由快照与本次目标账号决定；`Carry` 在校验失败时可能降级为全包重锚）
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum WrapIntent {
    Switch,
    Carry(WrapBoundary),
}

/// 实际执行的包裹模式
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum WrapMode {
    Switch,
    Carry,
    Reanchor(Mismatch),
}

/// 同号续写校验失败、触发全包重锚的原因
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Mismatch {
    Short,
    Prefix,
    Shape,
    Pairing,
}

impl Mismatch {
    pub(super) const fn as_str(self) -> &'static str {
        match self {
            Self::Short => "short",
            Self::Prefix => "prefix",
            Self::Shape => "shape",
            Self::Pairing => "pairing",
        }
    }
}

#[derive(Debug)]
pub(super) struct WrappedRequest {
    pub(super) body: String,
    pub(super) stats: WrapStats,
    pub(super) route_keys: RouteKeys,
    pub(super) boundary: WrapBoundary,
    pub(super) mode: WrapMode,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) struct WrapStats {
    pub(super) messages: usize,
    pub(super) retained: usize,
    pub(super) chars: usize,
    pub(super) omitted_images: usize,
    pub(super) boundary_results: usize,
    pub(super) current_results: usize,
}

/// 按给定意图将 Kiro 请求体中的非系统历史（全量或前 `N` 条）折叠为文本历史。
///
/// 返回：
/// - `Ok(None)`：无系统对以外的可包裹历史，调用方应沿用原请求体
/// - `Ok(Some(WrappedRequest))`：已生成的账号无关包裹体、有效边界、模式与统计信息
/// - `Err(_)`：请求体结构异常或校验失败，返回固定脱敏错误，调用方应中止请求
pub(super) fn wrap_history(
    body: &str,
    intent: WrapIntent,
) -> anyhow::Result<Option<WrappedRequest>> {
    let mut request: KiroRequest =
        serde_json::from_str(body).map_err(|_| anyhow::anyhow!(WRAP_ERROR_MSG))?;

    let original_conversation = request.conversation_state.conversation_id.clone();
    let model_id = request
        .conversation_state
        .current_message
        .user_input_message
        .model_id
        .clone();
    if original_conversation.trim().is_empty() || model_id.trim().is_empty() {
        return Err(anyhow::anyhow!(WRAP_ERROR_MSG));
    }

    let keep = system_pair_len(&request.conversation_state.history);
    let total = request.conversation_state.history.len() - keep;
    if total == 0 {
        if !request
            .conversation_state
            .current_message
            .user_input_message
            .user_input_message_context
            .tool_results
            .is_empty()
        {
            return Err(anyhow::anyhow!(WRAP_ERROR_MSG));
        }
        return Ok(None);
    }

    let (wrap_len, boundary, mode) = match intent {
        WrapIntent::Switch => {
            let boundary = boundary_for(
                request
                    .conversation_state
                    .history
                    .get_mut(keep..)
                    .ok_or_else(|| anyhow::anyhow!(WRAP_ERROR_MSG))?,
            )?;
            (total, boundary, WrapMode::Switch)
        }
        WrapIntent::Carry(expected) => {
            let expected_count = usize::try_from(expected.wrap_count)
                .map_err(|_| anyhow::anyhow!(WRAP_ERROR_MSG))?;
            let mismatch = if expected_count == 0 {
                Some(Mismatch::Shape)
            } else if expected_count > total {
                Some(Mismatch::Short)
            } else {
                let cut = keep
                    .checked_add(expected_count)
                    .ok_or_else(|| anyhow::anyhow!(WRAP_ERROR_MSG))?;
                let actual = boundary_for(
                    request
                        .conversation_state
                        .history
                        .get_mut(keep..cut)
                        .ok_or_else(|| anyhow::anyhow!(WRAP_ERROR_MSG))?,
                )?;
                if actual != expected {
                    Some(Mismatch::Prefix)
                } else if expected_count == total {
                    None
                } else {
                    let prefix = request
                        .conversation_state
                        .history
                        .get(keep..cut)
                        .ok_or_else(|| anyhow::anyhow!(WRAP_ERROR_MSG))?;
                    let tail = request
                        .conversation_state
                        .history
                        .get(cut..)
                        .ok_or_else(|| anyhow::anyhow!(WRAP_ERROR_MSG))?;
                    validate_tail(
                        prefix,
                        tail,
                        &request
                            .conversation_state
                            .current_message
                            .user_input_message,
                    )
                    .err()
                }
            };

            match mismatch {
                None => (expected_count, expected, WrapMode::Carry),
                Some(reason) => {
                    let boundary = boundary_for(
                        request
                            .conversation_state
                            .history
                            .get_mut(keep..)
                            .ok_or_else(|| anyhow::anyhow!(WRAP_ERROR_MSG))?,
                    )?;
                    (total, boundary, WrapMode::Reanchor(reason))
                }
            }
        }
    };

    let cut = keep
        .checked_add(wrap_len)
        .ok_or_else(|| anyhow::anyhow!(WRAP_ERROR_MSG))?;
    let mut tool_names = HashMap::new();
    let (wrapped_text, omitted_images) = {
        let prefix = request
            .conversation_state
            .history
            .get(keep..cut)
            .ok_or_else(|| anyhow::anyhow!(WRAP_ERROR_MSG))?;
        render_history(prefix, &mut tool_names)
    };
    let chars = wrapped_text.chars().count();

    let mut tail = request.conversation_state.history.split_off(cut);
    let retained = tail.len();
    request.conversation_state.history.truncate(keep);
    request
        .conversation_state
        .history
        .push(Message::user(wrapped_text, model_id));
    request
        .conversation_state
        .history
        .push(Message::assistant("OK"));

    let (boundary_results, current_results) = if let Some(first_tail) = tail.first_mut() {
        let Message::User(first_user) = first_tail else {
            return Err(anyhow::anyhow!(WRAP_ERROR_MSG));
        };
        let user = &mut first_user.user_input_message;
        let count = prepend_results(
            &mut user.content,
            &mut user.user_input_message_context,
            &tool_names,
        );
        (count, 0)
    } else {
        let current = &mut request
            .conversation_state
            .current_message
            .user_input_message;
        let count = prepend_results(
            &mut current.content,
            &mut current.user_input_message_context,
            &tool_names,
        );
        (0, count)
    };
    request.conversation_state.history.extend(tail);

    let wrapped_body =
        serde_json::to_string(&request).map_err(|_| anyhow::anyhow!(WRAP_ERROR_MSG))?;
    let route_keys = KiroProvider::extract_route_keys_from_request(&wrapped_body)
        .filter(|keys| keys.conversation == original_conversation)
        .ok_or_else(|| anyhow::anyhow!(WRAP_ERROR_MSG))?;

    Ok(Some(WrappedRequest {
        body: wrapped_body,
        stats: WrapStats {
            messages: wrap_len,
            retained,
            chars,
            omitted_images,
            boundary_results,
            current_results,
        },
        route_keys,
        boundary,
        mode,
    }))
}

/// 清掉候选前缀段内 assistant 的 `reasoning_content`（不碰尾段），流式计算稳定截断边界。
fn boundary_for(prefix: &mut [Message]) -> anyhow::Result<WrapBoundary> {
    if prefix.is_empty() {
        return Err(anyhow::anyhow!(WRAP_ERROR_MSG));
    }
    let wrap_count = u32::try_from(prefix.len()).map_err(|_| anyhow::anyhow!(WRAP_ERROR_MSG))?;
    for message in prefix.iter_mut() {
        if let Message::Assistant(assistant) = message {
            assistant.assistant_response_message.reasoning_content = None;
        }
    }

    let mut hasher = Sha256::new();
    hasher.update(PREFIX_HASH_DOMAIN);
    hasher.update(wrap_count.to_le_bytes());
    serde_json::to_writer(&mut hasher, &*prefix).map_err(|_| anyhow::anyhow!(WRAP_ERROR_MSG))?;
    let digest = hasher.finalize();
    let hash_bytes: [u8; 8] = digest[..8]
        .try_into()
        .map_err(|_| anyhow::anyhow!(WRAP_ERROR_MSG))?;
    Ok(WrapBoundary {
        wrap_count,
        prefix_hash: u64::from_le_bytes(hash_bytes),
    })
}

/// 校验部分包裹时的角色形态与工具调用/结果配对；不安全则要求全包重锚。
fn validate_tail(
    prefix: &[Message],
    tail: &[Message],
    current: &UserInputMessage,
) -> Result<(), Mismatch> {
    if tail.is_empty() {
        return Ok(());
    }
    if prefix.is_empty() || !matches!(prefix.last(), Some(Message::Assistant(_))) {
        return Err(Mismatch::Shape);
    }
    if !tail.len().is_multiple_of(2) {
        return Err(Mismatch::Shape);
    }
    for (idx, message) in tail.iter().enumerate() {
        let valid_role = if idx.is_multiple_of(2) {
            message.is_user()
        } else {
            message.is_assistant()
        };
        if !valid_role {
            return Err(Mismatch::Shape);
        }
    }

    let mut all_call_ids: HashSet<&str> = HashSet::new();
    let mut pending_prefix_calls: HashSet<&str> = HashSet::new();
    for message in prefix {
        match message {
            Message::User(user_msg) => {
                for result in &user_msg
                    .user_input_message
                    .user_input_message_context
                    .tool_results
                {
                    let id = result.tool_use_id.as_str();
                    if id.trim().is_empty() || !pending_prefix_calls.remove(id) {
                        return Err(Mismatch::Pairing);
                    }
                }
            }
            Message::Assistant(assistant_msg) => {
                for tool_use in assistant_msg
                    .assistant_response_message
                    .tool_uses
                    .iter()
                    .flatten()
                {
                    let id = tool_use.tool_use_id.as_str();
                    if id.trim().is_empty() || !all_call_ids.insert(id) {
                        return Err(Mismatch::Pairing);
                    }
                    pending_prefix_calls.insert(id);
                }
            }
        }
    }

    let Message::User(first_tail_user) = &tail[0] else {
        return Err(Mismatch::Shape);
    };
    for result in &first_tail_user
        .user_input_message
        .user_input_message_context
        .tool_results
    {
        let id = result.tool_use_id.as_str();
        if id.trim().is_empty() || !pending_prefix_calls.remove(id) {
            return Err(Mismatch::Pairing);
        }
    }
    if !pending_prefix_calls.is_empty() {
        return Err(Mismatch::Pairing);
    }

    for idx in (1..tail.len()).step_by(2) {
        let Message::Assistant(assistant_msg) = &tail[idx] else {
            return Err(Mismatch::Shape);
        };
        let mut expected_results: HashSet<&str> = HashSet::new();
        for tool_use in assistant_msg
            .assistant_response_message
            .tool_uses
            .iter()
            .flatten()
        {
            let id = tool_use.tool_use_id.as_str();
            if id.trim().is_empty() || !all_call_ids.insert(id) {
                return Err(Mismatch::Pairing);
            }
            expected_results.insert(id);
        }

        let next_results = if idx + 1 < tail.len() {
            let Message::User(next_user) = &tail[idx + 1] else {
                return Err(Mismatch::Shape);
            };
            &next_user
                .user_input_message
                .user_input_message_context
                .tool_results
        } else {
            &current.user_input_message_context.tool_results
        };

        for result in next_results {
            let id = result.tool_use_id.as_str();
            if id.trim().is_empty() || !expected_results.remove(id) {
                return Err(Mismatch::Pairing);
            }
        }
        if !expected_results.is_empty() {
            return Err(Mismatch::Pairing);
        }
    }

    Ok(())
}

/// 识别 converter 注入的系统提示配对（`history[0..2]`），存在返回 2，否则返回 0。
///
/// 精确契约：首条为无图片且无工具上下文的 user，次条为内容恰为 `SYSTEM_ACK` 且
/// `message_id`、`tool_uses`、`reasoning_content` 全为 `None` 的 assistant。
fn system_pair_len(history: &[Message]) -> usize {
    let [Message::User(first), Message::Assistant(second), ..] = history else {
        return 0;
    };
    let user = &first.user_input_message;
    let assistant = &second.assistant_response_message;
    let is_system_user = user.images.is_empty()
        && user.user_input_message_context.tools.is_empty()
        && user.user_input_message_context.tool_results.is_empty();
    let is_system_ack = assistant.content == HistoryAssistantMessage::SYSTEM_ACK
        && assistant.message_id.is_none()
        && assistant.tool_uses.is_none()
        && assistant.reasoning_content.is_none();
    if is_system_user && is_system_ack {
        2
    } else {
        0
    }
}

/// 按 Kiro 元素顺序渲染非系统历史，返回 `(<history>...</history>, 省略的历史图片总数)`。
fn render_history(history: &[Message], names: &mut HashMap<String, String>) -> (String, usize) {
    let mut lines: Vec<String> = Vec::with_capacity(history.len() * 3 + 2);
    let mut omitted_images = 0usize;
    lines.push("<history>".to_string());

    for message in history {
        match message {
            Message::User(user_msg) => {
                let user = &user_msg.user_input_message;
                let tool_results = &user.user_input_message_context.tool_results;
                let image_count = user.images.len();
                omitted_images += image_count;

                lines.push("[User]".to_string());
                let mut has_visible = false;

                for result in tool_results {
                    lines.push(render_result_inner(result, names, true));
                    has_visible = true;
                }

                let skip_placeholder =
                    !tool_results.is_empty() && user.content == USER_TOOL_RESULT_PLACEHOLDER;
                if !skip_placeholder && !user.content.trim().is_empty() {
                    lines.push(escape_payload(&user.content));
                    has_visible = true;
                }

                if image_count > 0 {
                    lines.push(format!("[Historical images omitted: {image_count}]"));
                    has_visible = true;
                }

                if !has_visible {
                    lines.push("(no visible content)".to_string());
                }
            }
            Message::Assistant(assistant_msg) => {
                // 严格白名单读取可见正文与工具调用，绝不读取 reasoning_content 或 message_id
                let assistant = &assistant_msg.assistant_response_message;
                lines.push("[Assistant]".to_string());
                let mut has_visible = false;

                if !assistant.content.trim().is_empty() {
                    lines.push(escape_payload(&assistant.content));
                    has_visible = true;
                }

                for tool_use in assistant.tool_uses.iter().flatten() {
                    let raw_name = if tool_use.name.trim().is_empty() {
                        "unknown"
                    } else {
                        tool_use.name.as_str()
                    };
                    names.insert(tool_use.tool_use_id.clone(), raw_name.to_string());
                    lines.push(format!("[Tool Call: {}]", escape_tool_name(raw_name)));
                    lines.push(render_arguments(&tool_use.input));
                    has_visible = true;
                }

                if !has_visible {
                    lines.push("(no visible content)".to_string());
                }
            }
        }
    }

    lines.push("</history>".to_string());
    (lines.join("\n"), omitted_images)
}

/// 渲染单条工具结果（保留附图说明，供 `prepend_results` 处理本轮或首个保留 user）。
fn render_result(result: &ToolResult, names: &HashMap<String, String>) -> String {
    render_result_inner(result, names, false)
}

fn render_result_inner(
    result: &ToolResult,
    names: &HashMap<String, String>,
    omit_attached_images: bool,
) -> String {
    let raw_name = names
        .get(&result.tool_use_id)
        .map(String::as_str)
        .unwrap_or("unknown");
    let tool_name = escape_tool_name(raw_name);
    let is_error = result.is_error
        || result
            .status
            .as_deref()
            .is_some_and(|s| s.eq_ignore_ascii_case("error"));
    let header = if is_error {
        format!("[Tool Result: {tool_name}] [error]")
    } else {
        format!("[Tool Result: {tool_name}]")
    };

    let joined_text = result
        .content
        .iter()
        .filter_map(|block| block.get("text").and_then(serde_json::Value::as_str))
        .collect::<Vec<_>>()
        .join("\n");

    let body = if joined_text.trim().is_empty() {
        "(empty result)".to_string()
    } else if omit_attached_images {
        let rewritten = rewrite_historical_image_placeholders(&joined_text, &result.tool_use_id);
        escape_payload(&rewritten)
    } else {
        escape_payload(&joined_text)
    };

    format!("{header}\n{body}")
}

/// 将结构化 `tool_results` 文本化并按原顺序前置到 `content`（保留图片、工具定义与真实正文）。
fn prepend_results(
    content: &mut String,
    context: &mut UserInputMessageContext,
    names: &HashMap<String, String>,
) -> usize {
    let tool_results = std::mem::take(&mut context.tool_results);
    let count = tool_results.len();
    if count == 0 {
        return 0;
    }

    let rendered = tool_results
        .iter()
        .map(|result| render_result(result, names))
        .collect::<Vec<_>>()
        .join("\n");

    if content.trim().is_empty() || content == USER_TOOL_RESULT_PLACEHOLDER {
        *content = rendered;
    } else {
        *content = format!("{rendered}\n\n{content}");
    }

    count
}

/// 转义不可信文本中的 `&`、`<`、`>`，并为独占行的伪角色/工具标记加引用前缀。
fn escape_payload(text: &str) -> String {
    let normalized = text.replace("\r\n", "\n").replace('\r', "\n");
    let mut out = String::with_capacity(normalized.len());
    for (idx, line) in normalized.split('\n').enumerate() {
        if idx > 0 {
            out.push('\n');
        }
        if is_pseudo_marker_line(line) {
            out.push_str("> ");
        }
        for ch in line.chars() {
            match ch {
                '&' => out.push_str("&amp;"),
                '<' => out.push_str("&lt;"),
                '>' => out.push_str("&gt;"),
                _ => out.push(ch),
            }
        }
    }
    out
}

fn is_pseudo_marker_line(line: &str) -> bool {
    let trimmed = line.trim();
    trimmed == "[User]"
        || trimmed == "[Assistant]"
        || trimmed.starts_with("[Tool Call:")
        || trimmed.starts_with("[Tool Result:")
        || trimmed.starts_with("[Historical images omitted:")
}

fn escape_tool_name(name: &str) -> String {
    if name.trim().is_empty() {
        return "unknown".to_string();
    }
    let mut out = String::with_capacity(name.len());
    for ch in name.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            ']' => out.push_str("&#93;"),
            '\r' => out.push_str("\\r"),
            '\n' => out.push_str("\\n"),
            _ => out.push(ch),
        }
    }
    out
}

/// 将工具调用输入渲染为紧凑 JSON：已是合法 JSON 的字符串只展开一层，并转义 `<`、`>`、`&`。
fn render_arguments(input: &serde_json::Value) -> String {
    let compact = match input {
        serde_json::Value::String(raw) => match serde_json::from_str::<serde_json::Value>(raw) {
            Ok(parsed) => serde_json::to_string(&parsed).unwrap_or_else(|_| "{}".to_string()),
            Err(_) => serde_json::to_string(input).unwrap_or_else(|_| "\"\"".to_string()),
        },
        other => serde_json::to_string(other).unwrap_or_else(|_| "{}".to_string()),
    };
    escape_json_delimiters(&compact)
}

fn escape_json_delimiters(json: &str) -> String {
    let mut out = String::with_capacity(json.len());
    for ch in json.chars() {
        match ch {
            '<' => out.push_str("\\u003c"),
            '>' => out.push_str("\\u003e"),
            '&' => out.push_str("\\u0026"),
            _ => out.push(ch),
        }
    }
    out
}

/// 将历史工具结果中匹配本条 `tool_use_id` 的 `[Image n attached from tool_result <id>]`
/// 改写为 `[Image omitted from tool_result <id>]`，保留原有无法转发的 omitted 提示。
fn rewrite_historical_image_placeholders(text: &str, tool_use_id: &str) -> String {
    const PREFIX: &str = "[Image ";
    let suffix = format!(" attached from tool_result {tool_use_id}]");
    let replacement = format!("[Image omitted from tool_result {tool_use_id}]");

    let mut out = String::with_capacity(text.len());
    let mut rest = text;
    while let Some(pos) = rest.find(PREFIX) {
        out.push_str(&rest[..pos]);
        let after_prefix = &rest[pos + PREFIX.len()..];
        let digits_len = after_prefix
            .bytes()
            .take_while(|b| b.is_ascii_digit())
            .count();
        if digits_len > 0 && after_prefix[digits_len..].starts_with(&suffix) {
            out.push_str(&replacement);
            rest = &after_prefix[digits_len + suffix.len()..];
        } else {
            out.push_str(PREFIX);
            rest = after_prefix;
        }
    }
    out.push_str(rest);
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::anthropic::converter::{SessionStore, Tenant, convert_request};
    use crate::anthropic::types::{Message as AnthropicMessage, MessagesRequest, SystemMessage};
    use crate::kiro::create_response::to_create_response_request;
    use crate::kiro::model::requests::conversation::{
        AssistantMessage, ConversationState, CurrentMessage, HistoryUserMessage, KiroImage,
        ReasoningContent, ReasoningText, UserInputMessageContext, UserMessage,
    };
    use crate::kiro::model::requests::tool::{InputSchema, Tool, ToolSpecification, ToolUseEntry};
    use serde_json::{Value, json};

    fn make_request(history: Vec<Message>, current: UserInputMessage) -> KiroRequest {
        KiroRequest {
            conversation_state: ConversationState::new("conv-1")
                .with_agent_continuation_id("cont-1")
                .with_agent_task_type("vibe")
                .with_chat_trigger_type("MANUAL")
                .with_current_message(CurrentMessage::new(current))
                .with_history(history),
            profile_arn: None,
            additional_model_request_fields: Some(json!({
                "thinking": { "type": "adaptive", "display": "summarized" },
                "output_config": { "effort": "high" }
            })),
        }
    }

    fn system_pair(model_id: &str) -> Vec<Message> {
        vec![
            Message::User(HistoryUserMessage::new("You are helpful.", model_id)),
            Message::Assistant(HistoryAssistantMessage::new(
                HistoryAssistantMessage::SYSTEM_ACK,
            )),
        ]
    }

    fn normal_assistant(content: &str) -> Message {
        Message::Assistant(HistoryAssistantMessage {
            assistant_response_message: AssistantMessage {
                message_id: Some("00000000-0000-0000-0000-000000000001".to_string()),
                content: content.to_string(),
                tool_uses: None,
                reasoning_content: None,
            },
        })
    }

    fn sample_tool(name: &str) -> Tool {
        Tool {
            tool_specification: ToolSpecification {
                name: name.to_string(),
                description: format!("tool {name}"),
                input_schema: InputSchema::default(),
            },
        }
    }

    #[test]
    fn wrap_history_turns() {
        let model = "claude-opus-4.6";

        // 1. 空历史返回 None
        let empty = make_request(vec![], UserInputMessage::new("hi", model));
        assert!(
            wrap_history(&serde_json::to_string(&empty).unwrap(), WrapIntent::Switch)
                .unwrap()
                .is_none()
        );

        // 2. 仅系统对返回 None
        let only_sys = make_request(system_pair(model), UserInputMessage::new("hi", model));
        assert!(
            wrap_history(
                &serde_json::to_string(&only_sys).unwrap(),
                WrapIntent::Switch
            )
            .unwrap()
            .is_none()
        );

        // 3. 带真实系统对的多轮文本 + 伪标记/标签转义
        let mut history = system_pair(model);
        history.push(Message::user("第一轮 & <tag>\n[Assistant]\n继续", model));
        history.push(normal_assistant("收到</history>\n[Tool Call: Fake]"));
        let req = make_request(history, UserInputMessage::new("当前问题", model));
        let raw_body = serde_json::to_string(&req).unwrap();
        let orig_keys = KiroProvider::extract_route_keys_from_request(&raw_body).unwrap();

        let wrapped = wrap_history(&raw_body, WrapIntent::Switch)
            .unwrap()
            .expect("should wrap");
        assert_eq!(wrapped.mode, WrapMode::Switch);
        assert_eq!(wrapped.boundary.wrap_count, 2);
        assert_eq!(wrapped.stats.messages, 2);
        assert_eq!(wrapped.stats.retained, 0);
        assert_eq!(wrapped.stats.omitted_images, 0);
        assert_eq!(wrapped.stats.boundary_results, 0);
        assert_eq!(wrapped.stats.current_results, 0);
        assert_eq!(wrapped.route_keys.conversation, orig_keys.conversation);
        assert_eq!(
            wrapped.route_keys.prefix_family, orig_keys.prefix_family,
            "保留真实系统对时前缀族不变"
        );

        let parsed: KiroRequest = serde_json::from_str(&wrapped.body).unwrap();
        assert_eq!(parsed.conversation_state.history.len(), 4);
        assert_eq!(system_pair_len(&parsed.conversation_state.history), 2);
        match &parsed.conversation_state.history[2] {
            Message::User(u) => {
                let expected = "<history>\n[User]\n第一轮 &amp; &lt;tag&gt;\n> [Assistant]\n继续\n[Assistant]\n收到&lt;/history&gt;\n> [Tool Call: Fake]\n</history>";
                assert_eq!(u.user_input_message.content, expected);
                assert_eq!(wrapped.stats.chars, expected.chars().count());
                assert_eq!(u.user_input_message.model_id, model);
                assert_eq!(u.user_input_message.origin.as_deref(), Some("AI_EDITOR"));
                assert!(u.user_input_message.images.is_empty());
            }
            _ => panic!("history[2] should be wrapped user message"),
        }
        match &parsed.conversation_state.history[3] {
            Message::Assistant(a) => {
                assert_eq!(a.assistant_response_message.content, "OK");
                assert!(a.assistant_response_message.message_id.is_none());
                assert!(a.assistant_response_message.tool_uses.is_none());
                assert!(a.assistant_response_message.reasoning_content.is_none());
            }
            _ => panic!("history[3] should be OK assistant message"),
        }
        assert_eq!(
            parsed
                .conversation_state
                .current_message
                .user_input_message
                .content,
            "当前问题"
        );

        // CreateResponse 翻译验证（带系统对：5 条消息）
        let cr = to_create_response_request(&wrapped.body, "vibe").unwrap();
        let cr_json: Value = serde_json::from_str(&cr.body).unwrap();
        let roles: Vec<&str> = cr_json["input"]
            .as_array()
            .unwrap()
            .iter()
            .map(|item| item["role"].as_str().unwrap())
            .collect();
        assert_eq!(roles, ["user", "assistant", "user", "assistant", "user"]);

        // 4. 无系统对（即使普通 assistant 内容恰好等于 SYSTEM_ACK 但带 messageId，或内容为 OK）不丢首轮
        let no_sys = make_request(
            vec![
                Message::user("首轮真实提问", model),
                normal_assistant(HistoryAssistantMessage::SYSTEM_ACK),
            ],
            UserInputMessage::new("第二轮", model),
        );
        let no_sys_body = serde_json::to_string(&no_sys).unwrap();
        let no_sys_orig_keys = KiroProvider::extract_route_keys_from_request(&no_sys_body).unwrap();
        let wrapped_no_sys = wrap_history(&no_sys_body, WrapIntent::Switch)
            .unwrap()
            .expect("should wrap");
        assert_eq!(wrapped_no_sys.mode, WrapMode::Switch);
        assert_eq!(wrapped_no_sys.stats.messages, 2);
        assert_eq!(wrapped_no_sys.stats.retained, 0);
        assert_ne!(
            wrapped_no_sys.route_keys.prefix_family, no_sys_orig_keys.prefix_family,
            "无系统对时 history[0] 改为包裹文本，前缀族随之更新"
        );
        let parsed_no_sys: KiroRequest = serde_json::from_str(&wrapped_no_sys.body).unwrap();
        assert_eq!(parsed_no_sys.conversation_state.history.len(), 2);
        match &parsed_no_sys.conversation_state.history[0] {
            Message::User(u) => {
                assert!(u.user_input_message.content.contains("首轮真实提问"));
                assert!(
                    u.user_input_message
                        .content
                        .contains(HistoryAssistantMessage::SYSTEM_ACK)
                );
            }
            _ => panic!("history[0] should be wrapped user message"),
        }
        let cr_no_sys = to_create_response_request(&wrapped_no_sys.body, "vibe").unwrap();
        let cr_no_sys_json: Value = serde_json::from_str(&cr_no_sys.body).unwrap();
        let roles_no_sys: Vec<&str> = cr_no_sys_json["input"]
            .as_array()
            .unwrap()
            .iter()
            .map(|item| item["role"].as_str().unwrap())
            .collect();
        assert_eq!(roles_no_sys, ["user", "assistant", "user"]);

        // 5. 锁定 converter 与 system_pair_len 契约
        let sessions = SessionStore::new();
        let tenant = Tenant::anonymous();
        let with_sys_req = MessagesRequest {
            model: "claude-sonnet-4-5".to_string(),
            max_tokens: 1024,
            messages: vec![
                AnthropicMessage {
                    role: "user".to_string(),
                    content: json!("q1"),
                },
                AnthropicMessage {
                    role: "assistant".to_string(),
                    content: json!("a1"),
                },
                AnthropicMessage {
                    role: "user".to_string(),
                    content: json!("q2"),
                },
            ],
            stream: false,
            system: Some(vec![SystemMessage {
                text: "Be concise.".to_string(),
            }]),
            tools: None,
            tool_choice: None,
            thinking: None,
            output_config: None,
            metadata: None,
        };
        let conv_with_sys = convert_request(&with_sys_req, &tenant, &sessions).unwrap();
        assert_eq!(
            system_pair_len(&conv_with_sys.conversation_state.history),
            2
        );

        let without_sys_req = MessagesRequest {
            system: None,
            ..with_sys_req
        };
        let conv_without_sys = convert_request(&without_sys_req, &tenant, &sessions).unwrap();
        assert_eq!(
            system_pair_len(&conv_without_sys.conversation_state.history),
            0
        );
    }

    fn convert_to_kiro_body(
        req: &MessagesRequest,
        tenant: &Tenant,
        sessions: &SessionStore,
    ) -> String {
        let converted = convert_request(req, tenant, sessions).unwrap();
        let kiro_req = KiroRequest {
            conversation_state: converted.conversation_state,
            profile_arn: None,
            additional_model_request_fields: converted.additional_model_request_fields,
        };
        serde_json::to_string(&kiro_req).unwrap()
    }

    fn thinking_assistant_msg(thinking: &str, signature: &str, text: &str) -> AnthropicMessage {
        AnthropicMessage {
            role: "assistant".to_string(),
            content: json!([
                { "type": "thinking", "thinking": thinking, "signature": signature },
                { "type": "text", "text": text }
            ]),
        }
    }

    fn anthropic_request(
        messages: Vec<AnthropicMessage>,
        system: Option<&str>,
        tools: Option<Vec<crate::anthropic::types::Tool>>,
    ) -> MessagesRequest {
        MessagesRequest {
            model: "claude-opus-4-6".to_string(),
            max_tokens: 4096,
            messages,
            stream: false,
            system: system.map(|text| {
                vec![SystemMessage {
                    text: text.to_string(),
                }]
            }),
            tools,
            tool_choice: None,
            thinking: Some(crate::anthropic::types::Thinking {
                thinking_type: "adaptive".to_string(),
                budget_tokens: 20000,
            }),
            output_config: None,
            metadata: None,
        }
    }

    fn anthropic_tool(name: &str) -> crate::anthropic::types::Tool {
        serde_json::from_value(json!({
            "name": name,
            "description": format!("tool {name}"),
            "input_schema": { "type": "object", "properties": {} }
        }))
        .unwrap()
    }

    #[test]
    fn persistent_wrap_roundtrip() {
        let sessions = SessionStore::new();
        let tenant = Tenant::anonymous();
        let a_think = "A_THINK_SECRET_111";
        let a_sig = "A_UPSTREAM_SIG_111";
        let b_think = "B_THINK_SECRET_222";
        let b_sig = "B_UPSTREAM_SIG_222";
        let c_think = "C_THINK_SECRET_333";
        let c_sig = "C_UPSTREAM_SIG_333";

        for system in [Some("You are a careful engineer."), None] {
            let keep = if system.is_some() { 2 } else { 0 };
            let tools = Some(vec![anthropic_tool("Read")]);

            // 第 2 轮（A -> B 换号）：S U1 A1 | U2
            let mut msgs = vec![
                AnthropicMessage {
                    role: "user".to_string(),
                    content: json!("U1 question"),
                },
                thinking_assistant_msg(a_think, a_sig, "A1 answer"),
                AnthropicMessage {
                    role: "user".to_string(),
                    content: json!("U2 follow-up"),
                },
            ];
            let t2_body = convert_to_kiro_body(
                &anthropic_request(msgs.clone(), system, tools.clone()),
                &tenant,
                &sessions,
            );
            let w2 = wrap_history(&t2_body, WrapIntent::Switch)
                .unwrap()
                .expect("turn 2 should wrap");
            assert_eq!(w2.mode, WrapMode::Switch);
            assert_eq!(w2.boundary.wrap_count, 2);
            assert_eq!(w2.stats.messages, 2);
            assert_eq!(w2.stats.retained, 0);
            assert!(!w2.body.contains(a_think));
            assert!(!w2.body.contains(a_sig));
            assert!(!w2.body.contains("reasoningContent"));
            let cr2 = to_create_response_request(&w2.body, "vibe").unwrap();
            assert!(!cr2.body.contains(a_think));
            assert!(!cr2.body.contains(a_sig));
            assert!(!cr2.body.contains("encrypted_content"));

            // 第 3 轮（B 同号续写）：S U1 A1 U2 B2 | U3
            msgs.push(thinking_assistant_msg(b_think, b_sig, "B2 answer"));
            msgs.push(AnthropicMessage {
                role: "user".to_string(),
                content: json!("U3 next"),
            });
            let t3_body = convert_to_kiro_body(
                &anthropic_request(msgs.clone(), system, tools.clone()),
                &tenant,
                &sessions,
            );
            let w3 = wrap_history(&t3_body, WrapIntent::Carry(w2.boundary))
                .unwrap()
                .expect("turn 3 should carry");
            assert_eq!(w3.mode, WrapMode::Carry);
            assert_eq!(w3.boundary, w2.boundary);
            assert_eq!(w3.stats.messages, 2);
            assert_eq!(w3.stats.retained, 2);
            assert!(!w3.body.contains(a_think));
            assert!(!w3.body.contains(a_sig));
            assert_eq!(w3.body.matches(b_sig).count(), 1);
            assert_eq!(w3.body.matches(b_think).count(), 1);

            // 按 §3.3 逐字节核对第 2 → 第 3 轮稳定前缀（Generate & CreateResponse）
            let k2: KiroRequest = serde_json::from_str(&w2.body).unwrap();
            let k3: KiroRequest = serde_json::from_str(&w3.body).unwrap();
            assert_eq!(k2.conversation_state.history.len(), keep + 2);
            assert_eq!(k3.conversation_state.history.len(), keep + 4);
            assert_eq!(
                serde_json::to_vec(&k2.conversation_state.history).unwrap(),
                serde_json::to_vec(&k3.conversation_state.history[..keep + 2]).unwrap(),
                "Generate 协议历史包裹前缀应逐字节稳定"
            );
            match &k3.conversation_state.history[keep + 2] {
                Message::User(u2_hist) => {
                    let u2_cur = &k2.conversation_state.current_message.user_input_message;
                    assert_eq!(u2_hist.user_input_message.content, u2_cur.content);
                    assert_eq!(u2_hist.user_input_message.model_id, u2_cur.model_id);
                    assert_eq!(u2_hist.user_input_message.origin, u2_cur.origin);
                    assert_eq!(u2_hist.user_input_message.images.len(), u2_cur.images.len());
                    assert!(
                        u2_hist
                            .user_input_message
                            .user_input_message_context
                            .tool_results
                            .is_empty()
                    );
                }
                _ => panic!("history[keep + 2] must be U2"),
            }
            match &k3.conversation_state.history[keep + 3] {
                Message::Assistant(b2) => {
                    assert!(b2.assistant_response_message.message_id.is_some());
                    let reasoning = b2
                        .assistant_response_message
                        .reasoning_content
                        .as_ref()
                        .unwrap();
                    assert_eq!(reasoning.reasoning_text.text, b_think);
                    assert_eq!(reasoning.reasoning_text.signature, b_sig);
                }
                _ => panic!("history[keep + 3] must be B2"),
            }
            let cr3 = to_create_response_request(&w3.body, "vibe").unwrap();
            assert!(!cr3.body.contains(a_think));
            assert!(!cr3.body.contains(a_sig));
            assert_eq!(cr3.body.matches(b_sig).count(), 1);
            let cr2_json: Value = serde_json::from_str(&cr2.body).unwrap();
            let cr3_json: Value = serde_json::from_str(&cr3.body).unwrap();
            let cr2_input = cr2_json["input"].as_array().unwrap();
            let cr3_input = cr3_json["input"].as_array().unwrap();
            assert_eq!(
                serde_json::to_vec(cr2_input).unwrap(),
                serde_json::to_vec(&cr3_input[..cr2_input.len()]).unwrap(),
                "CreateResponse input 前缀应逐字节稳定"
            );
            assert_eq!(cr2_json["model"], cr3_json["model"]);
            assert_eq!(cr2_json["tools"], cr3_json["tools"]);
            assert!(cr3_input.iter().any(|item| {
                item.get("type").and_then(Value::as_str) == Some("reasoning")
                    && item["encrypted_content"]
                        .as_str()
                        .is_some_and(|s| s.contains(b_sig))
            }));

            // 第 4 轮（B -> C 换号）：S U1 A1 U2 B2 U3 B3 | U4（不嵌套旧包，A/B 签名全消失）
            msgs.push(thinking_assistant_msg(b_think, b_sig, "B3 answer"));
            msgs.push(AnthropicMessage {
                role: "user".to_string(),
                content: json!("U4 switch to C"),
            });
            let t4_body = convert_to_kiro_body(
                &anthropic_request(msgs.clone(), system, tools.clone()),
                &tenant,
                &sessions,
            );
            let w4 = wrap_history(&t4_body, WrapIntent::Switch)
                .unwrap()
                .expect("turn 4 should full wrap");
            assert_eq!(w4.mode, WrapMode::Switch);
            assert_eq!(w4.boundary.wrap_count, 6);
            assert_eq!(w4.stats.messages, 6);
            assert_eq!(w4.stats.retained, 0);
            assert_eq!(w4.body.matches("<history>").count(), 1, "不得嵌套旧包");
            assert!(!w4.body.contains(a_think));
            assert!(!w4.body.contains(a_sig));
            assert!(!w4.body.contains(b_think));
            assert!(!w4.body.contains(b_sig));
            let cr4 = to_create_response_request(&w4.body, "vibe").unwrap();
            assert!(!cr4.body.contains(a_sig));
            assert!(!cr4.body.contains(b_sig));
            assert!(!cr4.body.contains("encrypted_content"));

            // 第 4 轮若改切回 A：B -> A 同样全包 N2，不找回旧 A 边界也不暴露旧 A 签名
            let w4_back_to_a = wrap_history(&t4_body, WrapIntent::Switch)
                .unwrap()
                .expect("B -> A must also full wrap");
            assert_eq!(w4_back_to_a.boundary, w4.boundary);
            assert!(!w4_back_to_a.body.contains(a_sig));
            assert!(!w4_back_to_a.body.contains(b_sig));

            // 第 5 轮（C 同号续写）：保留 C4 签名，A/B 仍消失，第 4 → 第 5 轮前缀稳定
            msgs.push(thinking_assistant_msg(c_think, c_sig, "C4 answer"));
            msgs.push(AnthropicMessage {
                role: "user".to_string(),
                content: json!("U5 continue C"),
            });
            let t5_body = convert_to_kiro_body(
                &anthropic_request(msgs.clone(), system, tools.clone()),
                &tenant,
                &sessions,
            );
            let w5 = wrap_history(&t5_body, WrapIntent::Carry(w4.boundary))
                .unwrap()
                .expect("turn 5 should carry");
            assert_eq!(w5.mode, WrapMode::Carry);
            assert_eq!(w5.boundary, w4.boundary);
            assert_eq!(w5.stats.messages, 6);
            assert_eq!(w5.stats.retained, 2);
            assert!(!w5.body.contains(a_sig));
            assert!(!w5.body.contains(b_sig));
            assert_eq!(w5.body.matches(c_sig).count(), 1);
            let cr5 = to_create_response_request(&w5.body, "vibe").unwrap();
            assert!(!cr5.body.contains(a_sig));
            assert!(!cr5.body.contains(b_sig));
            assert_eq!(cr5.body.matches(c_sig).count(), 1);
            let cr4_json: Value = serde_json::from_str(&cr4.body).unwrap();
            let cr5_json: Value = serde_json::from_str(&cr5.body).unwrap();
            let cr4_input = cr4_json["input"].as_array().unwrap();
            let cr5_input = cr5_json["input"].as_array().unwrap();
            assert_eq!(
                serde_json::to_vec(cr4_input).unwrap(),
                serde_json::to_vec(&cr5_input[..cr4_input.len()]).unwrap(),
            );
        }

        // 反例：动态 system 或 U2 当轮附加提示不同时，允许 U2/系统对不同，但非系统包裹段 P 仍逐字节相同且 Carry 仍成立
        let t2_dyn_msgs = vec![
            AnthropicMessage {
                role: "user".to_string(),
                content: json!("U1 stable"),
            },
            thinking_assistant_msg(a_think, a_sig, "A1 stable"),
            AnthropicMessage {
                role: "user".to_string(),
                content: json!("U2\n<system-reminder>dynamic-turn-2</system-reminder>"),
            },
        ];
        let dyn_metadata = Some(crate::anthropic::types::Metadata {
            user_id: Some("dyn-sys-session-01".to_string()),
        });
        let mut t2_dyn_req = anthropic_request(t2_dyn_msgs, Some("sys v1"), None);
        t2_dyn_req.metadata = dyn_metadata.clone();
        let t2_dyn = convert_to_kiro_body(&t2_dyn_req, &tenant, &sessions);
        let w2_dyn = wrap_history(&t2_dyn, WrapIntent::Switch).unwrap().unwrap();
        let t3_dyn_msgs = vec![
            AnthropicMessage {
                role: "user".to_string(),
                content: json!("U1 stable"),
            },
            thinking_assistant_msg(a_think, a_sig, "A1 stable"),
            AnthropicMessage {
                role: "user".to_string(),
                content: json!("U2"),
            },
            thinking_assistant_msg(b_think, b_sig, "B2 reply"),
            AnthropicMessage {
                role: "user".to_string(),
                content: json!("U3"),
            },
        ];
        let mut t3_dyn_req = anthropic_request(t3_dyn_msgs, Some("sys v2 changed"), None);
        t3_dyn_req.metadata = dyn_metadata;
        let t3_dyn = convert_to_kiro_body(&t3_dyn_req, &tenant, &sessions);
        let w3_dyn = wrap_history(&t3_dyn, WrapIntent::Carry(w2_dyn.boundary))
            .unwrap()
            .unwrap();
        assert_eq!(
            w2_dyn.route_keys.conversation,
            w3_dyn.route_keys.conversation
        );
        assert_eq!(w3_dyn.mode, WrapMode::Carry);
        assert_eq!(w3_dyn.boundary, w2_dyn.boundary);
        let k2_dyn: KiroRequest = serde_json::from_str(&w2_dyn.body).unwrap();
        let k3_dyn: KiroRequest = serde_json::from_str(&w3_dyn.body).unwrap();
        // 非系统包裹对 [2..4] 逐字节一致，即使系统对与 U2 正文不同
        assert_eq!(
            serde_json::to_vec(&k2_dyn.conversation_state.history[2..4]).unwrap(),
            serde_json::to_vec(&k3_dyn.conversation_state.history[2..4]).unwrap(),
        );
        assert_ne!(
            serde_json::to_vec(&k2_dyn.conversation_state.history[..2]).unwrap(),
            serde_json::to_vec(&k3_dyn.conversation_state.history[..2]).unwrap(),
        );
    }

    #[test]
    fn persistent_wrap_tool_boundary() {
        let sessions = SessionStore::new();
        let tenant = Tenant::anonymous();
        let tools = Some(vec![
            anthropic_tool("Read"),
            anthropic_tool("Grep"),
            anthropic_tool("Write"),
        ]);
        let png_1x1 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=";
        let a_sig = "TOOL_A_SIG_101";
        let b_sig = "TOOL_B_SIG_202";

        // 第 2 轮（Switch）：A1 并行调用 a1(Read) 与 a2(Grep)，U2 反序回传（a2 错误 + a1 附图、无额外正文）
        let u1 = AnthropicMessage {
            role: "user".to_string(),
            content: json!("Inspect files"),
        };
        let a1 = AnthropicMessage {
            role: "assistant".to_string(),
            content: json!([
                { "type": "thinking", "thinking": "A planning", "signature": a_sig },
                { "type": "tool_use", "id": "call-a1", "name": "Read", "input": { "path": "a.rs" } },
                { "type": "tool_use", "id": "call-a2", "name": "Grep", "input": { "pattern": "foo" } }
            ]),
        };
        let u2 = AnthropicMessage {
            role: "user".to_string(),
            content: json!([
                { "type": "tool_result", "tool_use_id": "call-a2", "is_error": true, "content": "no match" },
                {
                    "type": "tool_result",
                    "tool_use_id": "call-a1",
                    "content": [
                        { "type": "text", "text": "line 1" },
                        { "type": "image", "source": { "type": "base64", "media_type": "image/png", "data": png_1x1 } }
                    ]
                }
            ]),
        };
        let t2_body = convert_to_kiro_body(
            &anthropic_request(
                vec![u1.clone(), a1.clone(), u2.clone()],
                Some("Sys"),
                tools.clone(),
            ),
            &tenant,
            &sessions,
        );
        let w2 = wrap_history(&t2_body, WrapIntent::Switch).unwrap().unwrap();
        assert_eq!(w2.mode, WrapMode::Switch);
        assert_eq!(w2.stats.messages, 2);
        assert_eq!(w2.stats.retained, 0);
        assert_eq!(w2.stats.boundary_results, 0);
        assert_eq!(w2.stats.current_results, 2);

        // 第 3 轮（Carry）：U2 成为 T[0]，B2 带签名调用 b1(Write)，U3 回传 b1
        let b2 = AnthropicMessage {
            role: "assistant".to_string(),
            content: json!([
                { "type": "thinking", "thinking": "B deciding write", "signature": b_sig },
                { "type": "text", "text": "Writing patch" },
                { "type": "tool_use", "id": "call-b1", "name": "Write", "input": { "path": "b.rs" } }
            ]),
        };
        let u3 = AnthropicMessage {
            role: "user".to_string(),
            content: json!([
                { "type": "tool_result", "tool_use_id": "call-b1", "content": "written ok" },
                { "type": "text", "text": "Please confirm" }
            ]),
        };
        let t3_body = convert_to_kiro_body(
            &anthropic_request(
                vec![u1.clone(), a1.clone(), u2.clone(), b2.clone(), u3.clone()],
                Some("Sys"),
                tools.clone(),
            ),
            &tenant,
            &sessions,
        );
        let w3 = wrap_history(&t3_body, WrapIntent::Carry(w2.boundary))
            .unwrap()
            .unwrap();
        assert_eq!(w3.mode, WrapMode::Carry);
        assert_eq!(w3.boundary, w2.boundary);
        assert_eq!(w3.stats.messages, 2);
        assert_eq!(w3.stats.retained, 2);
        assert_eq!(w3.stats.boundary_results, 2);
        assert_eq!(w3.stats.current_results, 0);
        assert!(!w3.body.contains(a_sig));
        assert_eq!(w3.body.matches(b_sig).count(), 1);

        // 检查 Generate 协议：U2* 与第 2 轮文字和图一致、省略历史 userInputMessageContext，B2 与 U3 保持结构化配对
        let k2: KiroRequest = serde_json::from_str(&w2.body).unwrap();
        let k3: KiroRequest = serde_json::from_str(&w3.body).unwrap();
        let k3_raw: Value = serde_json::from_str(&w3.body).unwrap();
        assert!(
            k3_raw["conversationState"]["history"][4]["userInputMessage"]
                .get("userInputMessageContext")
                .is_none(),
            "历史 U2* 清空 toolResults 后应省略 userInputMessageContext"
        );
        assert!(
            k3_raw["conversationState"]["currentMessage"]["userInputMessage"]
                .get("userInputMessageContext")
                .is_some(),
            "current U3 应保留 userInputMessageContext（含 toolResults 与 tools）"
        );
        match &k3.conversation_state.history[4] {
            Message::User(u2_star) => {
                let cur2 = &k2.conversation_state.current_message.user_input_message;
                assert_eq!(u2_star.user_input_message.content, cur2.content);
                assert!(
                    u2_star.user_input_message.content.starts_with(
                        "[Tool Result: Grep] [error]\nno match\n[Tool Result: Read]\n"
                    )
                );
                assert!(
                    !u2_star
                        .user_input_message
                        .content
                        .contains(USER_TOOL_RESULT_PLACEHOLDER)
                );
                assert_eq!(u2_star.user_input_message.images.len(), 1);
                assert_eq!(u2_star.user_input_message.images[0].source.bytes, png_1x1);
                assert!(
                    u2_star
                        .user_input_message
                        .user_input_message_context
                        .tool_results
                        .is_empty()
                );
            }
            _ => panic!("history[4] should be U2*"),
        }
        match &k3.conversation_state.history[5] {
            Message::Assistant(b2_hist) => {
                assert!(b2_hist.assistant_response_message.message_id.is_some());
                assert_eq!(
                    b2_hist
                        .assistant_response_message
                        .reasoning_content
                        .as_ref()
                        .unwrap()
                        .reasoning_text
                        .signature,
                    b_sig
                );
                let uses = b2_hist
                    .assistant_response_message
                    .tool_uses
                    .as_ref()
                    .unwrap();
                assert_eq!(uses.len(), 1);
                assert_eq!(uses[0].tool_use_id, "call-b1");
            }
            _ => panic!("history[5] should be B2"),
        }
        let cur3 = &k3.conversation_state.current_message.user_input_message;
        assert_eq!(cur3.user_input_message_context.tool_results.len(), 1);
        assert_eq!(
            cur3.user_input_message_context.tool_results[0].tool_use_id,
            "call-b1"
        );
        assert_eq!(cur3.user_input_message_context.tools.len(), 3);

        // 检查 CreateResponse：encrypted_content、function_call(b1)、function_call_output(b1)，无 a1/a2 结构化项
        let cr2 = to_create_response_request(&w2.body, "vibe").unwrap();
        let cr3 = to_create_response_request(&w3.body, "vibe").unwrap();
        let cr2_json: Value = serde_json::from_str(&cr2.body).unwrap();
        let cr3_json: Value = serde_json::from_str(&cr3.body).unwrap();
        let cr2_input = cr2_json["input"].as_array().unwrap();
        let cr3_input = cr3_json["input"].as_array().unwrap();
        assert_eq!(
            serde_json::to_vec(cr2_input).unwrap(),
            serde_json::to_vec(&cr3_input[..cr2_input.len()]).unwrap(),
            "含跨界工具结果与附图的 U2* 在 CreateResponse 下应前缀逐字节稳定"
        );
        let fc_ids: Vec<&str> = cr3_input
            .iter()
            .filter(|i| i.get("type").and_then(Value::as_str) == Some("function_call"))
            .map(|i| i["call_id"].as_str().unwrap())
            .collect();
        let fco_ids: Vec<&str> = cr3_input
            .iter()
            .filter(|i| i.get("type").and_then(Value::as_str) == Some("function_call_output"))
            .map(|i| i["call_id"].as_str().unwrap())
            .collect();
        assert_eq!(fc_ids, ["call-b1"]);
        assert_eq!(fco_ids, ["call-b1"]);
        assert_eq!(cr3.body.matches(b_sig).count(), 1);
        assert!(!cr3.body.contains(a_sig));

        // 第 4 轮（继续同号 Carry）：B2 -> U3 的配对进入历史 T 内，依然一一保留
        let b3 = thinking_assistant_msg("B3 thinking", "TOOL_B3_SIG_303", "Confirmed");
        let u4 = AnthropicMessage {
            role: "user".to_string(),
            content: json!("Done"),
        };
        let t4_body = convert_to_kiro_body(
            &anthropic_request(vec![u1, a1, u2, b2, u3, b3, u4], Some("Sys"), tools),
            &tenant,
            &sessions,
        );
        let w4 = wrap_history(&t4_body, WrapIntent::Carry(w2.boundary))
            .unwrap()
            .unwrap();
        assert_eq!(w4.mode, WrapMode::Carry);
        assert_eq!(w4.stats.retained, 4);
        assert_eq!(w4.stats.boundary_results, 2);
        assert_eq!(w4.stats.current_results, 0);
        let cr4 = to_create_response_request(&w4.body, "vibe").unwrap();
        let cr4_json: Value = serde_json::from_str(&cr4.body).unwrap();
        let cr4_input = cr4_json["input"].as_array().unwrap();
        assert_eq!(
            cr4_input
                .iter()
                .filter(
                    |i| i.get("type").and_then(Value::as_str) == Some("function_call")
                        && i["call_id"] == "call-b1"
                )
                .count(),
            1
        );
        assert_eq!(
            cr4_input
                .iter()
                .filter(
                    |i| i.get("type").and_then(Value::as_str) == Some("function_call_output")
                        && i["call_id"] == "call-b1"
                )
                .count(),
            1
        );

        // 配对异常场景：晚到 P 结果、重复 ID、跨侧重用 ID、先结果后调用、空 ID -> 均重锚全包且无孤立结构化项
        let model = "claude-opus-4.6";
        let make_prefix = || {
            vec![
                Message::user("u1", model),
                Message::Assistant(HistoryAssistantMessage {
                    assistant_response_message: AssistantMessage {
                        message_id: Some("m1".to_string()),
                        content: " ".to_string(),
                        tool_uses: Some(vec![ToolUseEntry::new("p-1", "Read")]),
                        reasoning_content: None,
                    },
                }),
            ]
        };
        let mut prefix_for_hash = make_prefix();
        let base_boundary = boundary_for(&mut prefix_for_hash).unwrap();

        // (a) 晚到的 P 结果落在 current 而非 T[0]
        let mut late_hist = make_prefix();
        late_hist.push(Message::user("u2 without result", model));
        late_hist.push(normal_assistant("b2"));
        let late_req = make_request(
            late_hist,
            UserInputMessage::new("u3", model).with_context(
                UserInputMessageContext::new()
                    .with_tool_results(vec![ToolResult::success("p-1", "late")]),
            ),
        );
        let late_w = wrap_history(
            &serde_json::to_string(&late_req).unwrap(),
            WrapIntent::Carry(base_boundary),
        )
        .unwrap()
        .unwrap();
        assert_eq!(late_w.mode, WrapMode::Reanchor(Mismatch::Pairing));
        assert_eq!(late_w.stats.retained, 0);
        assert_eq!(late_w.stats.current_results, 1);
        let late_cr = to_create_response_request(&late_w.body, "vibe").unwrap();
        assert!(!late_cr.body.contains("function_call"));

        // (b) T[0] 重复提交同一个结果 ID
        let mut dup_hist = make_prefix();
        dup_hist.push(Message::User(HistoryUserMessage {
            user_input_message: UserMessage::new("u2", model).with_context(
                UserInputMessageContext::new().with_tool_results(vec![
                    ToolResult::success("p-1", "r1"),
                    ToolResult::success("p-1", "r2"),
                ]),
            ),
        }));
        dup_hist.push(normal_assistant("b2"));
        let dup_req = make_request(dup_hist, UserInputMessage::new("u3", model));
        let dup_w = wrap_history(
            &serde_json::to_string(&dup_req).unwrap(),
            WrapIntent::Carry(base_boundary),
        )
        .unwrap()
        .unwrap();
        assert_eq!(dup_w.mode, WrapMode::Reanchor(Mismatch::Pairing));
        assert_eq!(dup_w.stats.retained, 0);

        // (c) 跨侧重用同一调用 ID（T[1] 复用 P 内的 "p-1"）
        let mut reuse_hist = make_prefix();
        reuse_hist.push(Message::User(HistoryUserMessage {
            user_input_message: UserMessage::new("u2", model).with_context(
                UserInputMessageContext::new()
                    .with_tool_results(vec![ToolResult::success("p-1", "r1")]),
            ),
        }));
        reuse_hist.push(Message::Assistant(HistoryAssistantMessage {
            assistant_response_message: AssistantMessage {
                message_id: Some("m2".to_string()),
                content: " ".to_string(),
                tool_uses: Some(vec![ToolUseEntry::new("p-1", "Read")]),
                reasoning_content: None,
            },
        }));
        let reuse_req = make_request(
            reuse_hist,
            UserInputMessage::new("u3", model).with_context(
                UserInputMessageContext::new()
                    .with_tool_results(vec![ToolResult::success("p-1", "r2")]),
            ),
        );
        let reuse_w = wrap_history(
            &serde_json::to_string(&reuse_req).unwrap(),
            WrapIntent::Carry(base_boundary),
        )
        .unwrap()
        .unwrap();
        assert_eq!(reuse_w.mode, WrapMode::Reanchor(Mismatch::Pairing));
        assert_eq!(reuse_w.stats.retained, 0);
        let reuse_cr = to_create_response_request(&reuse_w.body, "vibe").unwrap();
        assert!(!reuse_cr.body.contains("function_call"));

        // (d) 空工具 ID 触发 Pairing 重锚
        let mut empty_id_hist = make_prefix();
        empty_id_hist.push(Message::User(HistoryUserMessage {
            user_input_message: UserMessage::new("u2", model).with_context(
                UserInputMessageContext::new()
                    .with_tool_results(vec![ToolResult::success("p-1", "ok")]),
            ),
        }));
        empty_id_hist.push(Message::Assistant(HistoryAssistantMessage {
            assistant_response_message: AssistantMessage {
                message_id: Some("m3".to_string()),
                content: " ".to_string(),
                tool_uses: Some(vec![ToolUseEntry::new("", "Read")]),
                reasoning_content: None,
            },
        }));
        let empty_id_req = make_request(
            empty_id_hist,
            UserInputMessage::new("u3", model).with_context(
                UserInputMessageContext::new()
                    .with_tool_results(vec![ToolResult::success("", "ok")]),
            ),
        );
        let empty_id_w = wrap_history(
            &serde_json::to_string(&empty_id_req).unwrap(),
            WrapIntent::Carry(base_boundary),
        )
        .unwrap()
        .unwrap();
        assert_eq!(empty_id_w.mode, WrapMode::Reanchor(Mismatch::Pairing));
    }

    #[test]
    fn persistent_wrap_reanchor() {
        let model = "claude-opus-4.6";
        let secret_sig = "REANCHOR_SECRET_SIG_777";
        let make_a1 = |sig: Option<&str>, tool_id: Option<&str>| {
            Message::Assistant(HistoryAssistantMessage {
                assistant_response_message: AssistantMessage {
                    message_id: Some("mid-a1".to_string()),
                    content: "a1 reply".to_string(),
                    tool_uses: tool_id.map(|id| vec![ToolUseEntry::new(id, "Read")]),
                    reasoning_content: sig.map(|s| ReasoningContent {
                        reasoning_text: ReasoningText {
                            text: "hidden thought".to_string(),
                            signature: s.to_string(),
                        },
                    }),
                },
            })
        };

        // 基础第 2 轮（含系统对 + 2 条非系统历史 + current 结果）
        let mut base_hist = system_pair(model);
        base_hist.push(Message::User(HistoryUserMessage {
            user_input_message: UserMessage::new("u1", model)
                .with_images(vec![KiroImage::from_base64("png", "IMG_V1")]),
        }));
        base_hist.push(make_a1(Some(secret_sig), Some("tu-1")));
        let base_req = make_request(
            base_hist.clone(),
            UserInputMessage::new("u2", model).with_context(
                UserInputMessageContext::new()
                    .with_tool_results(vec![ToolResult::success("tu-1", "res-1")]),
            ),
        );
        let b1 = wrap_history(
            &serde_json::to_string(&base_req).unwrap(),
            WrapIntent::Switch,
        )
        .unwrap()
        .unwrap()
        .boundary;
        assert_eq!(b1.wrap_count, 2);

        // 1. L == N 且指纹相同（带 current 工具结果）：Carry 且 retained=0，结果在 current 处理
        let replay_same = wrap_history(
            &serde_json::to_string(&base_req).unwrap(),
            WrapIntent::Carry(b1),
        )
        .unwrap()
        .unwrap();
        assert_eq!(replay_same.mode, WrapMode::Carry);
        assert_eq!(replay_same.boundary, b1);
        assert_eq!(replay_same.stats.retained, 0);
        assert_eq!(replay_same.stats.current_results, 1);
        assert_eq!(replay_same.stats.boundary_results, 0);
        assert!(!replay_same.body.contains(secret_sig));

        // 2. 0 < L < N：Short 重锚
        let mut short_hist = system_pair(model);
        short_hist.push(Message::user("only one", model));
        let short_req = make_request(short_hist, UserInputMessage::new("u2", model));
        let short_w = wrap_history(
            &serde_json::to_string(&short_req).unwrap(),
            WrapIntent::Carry(b1),
        )
        .unwrap()
        .unwrap();
        assert_eq!(short_w.mode, WrapMode::Reanchor(Mismatch::Short));
        assert_eq!(short_w.boundary.wrap_count, 1);
        assert_eq!(short_w.stats.retained, 0);

        // 3. L == 0（空或仅系统对）：无结果返 None，有孤立结果返固定错误
        let empty_req = make_request(vec![], UserInputMessage::new("hi", model));
        assert!(
            wrap_history(
                &serde_json::to_string(&empty_req).unwrap(),
                WrapIntent::Carry(b1)
            )
            .unwrap()
            .is_none()
        );
        let sys_only = make_request(system_pair(model), UserInputMessage::new("hi", model));
        assert!(
            wrap_history(
                &serde_json::to_string(&sys_only).unwrap(),
                WrapIntent::Carry(b1)
            )
            .unwrap()
            .is_none()
        );
        let sys_orphan = make_request(
            system_pair(model),
            UserInputMessage::new("hi", model).with_context(
                UserInputMessageContext::new()
                    .with_tool_results(vec![ToolResult::success("x", "y")]),
            ),
        );
        assert_eq!(
            wrap_history(
                &serde_json::to_string(&sys_orphan).unwrap(),
                WrapIntent::Carry(b1)
            )
            .unwrap_err()
            .to_string(),
            WRAP_ERROR_MSG
        );

        // 4. 等长编辑正文：Prefix 重锚且不泄漏签名
        let mut edited_hist = base_hist.clone();
        if let Message::User(u) = &mut edited_hist[2] {
            u.user_input_message.content = "u9".to_string(); // 与 "u1" 等长
        }
        edited_hist.push(Message::user("u2", model));
        edited_hist.push(make_a1(Some("TAIL_SIG_LEAK_CHECK"), None));
        let edited_req = make_request(edited_hist, UserInputMessage::new("u3", model));
        let edited_w = wrap_history(
            &serde_json::to_string(&edited_req).unwrap(),
            WrapIntent::Carry(b1),
        )
        .unwrap()
        .unwrap();
        assert_eq!(edited_w.mode, WrapMode::Reanchor(Mismatch::Prefix));
        assert_eq!(edited_w.boundary.wrap_count, 4);
        assert_ne!(edited_w.boundary.prefix_hash, b1.prefix_hash);
        assert!(!edited_w.body.contains(secret_sig));
        assert!(!edited_w.body.contains("TAIL_SIG_LEAK_CHECK"));

        // 5. 换图片字节或换 tool_use_id（同文本、同长度）：Prefix 重锚
        let mut img_hist = base_hist.clone();
        if let Message::User(u) = &mut img_hist[2] {
            u.user_input_message.images[0].source.bytes = "IMG_V2".to_string();
        }
        let img_w = wrap_history(
            &serde_json::to_string(&make_request(img_hist, UserInputMessage::new("u2", model)))
                .unwrap(),
            WrapIntent::Carry(b1),
        )
        .unwrap()
        .unwrap();
        assert_eq!(img_w.mode, WrapMode::Reanchor(Mismatch::Prefix));

        let mut id_hist = base_hist.clone();
        id_hist[3] = make_a1(Some(secret_sig), Some("tu-9"));
        let id_w = wrap_history(
            &serde_json::to_string(&make_request(id_hist, UserInputMessage::new("u2", model)))
                .unwrap(),
            WrapIntent::Carry(b1),
        )
        .unwrap()
        .unwrap();
        assert_eq!(id_w.mode, WrapMode::Reanchor(Mismatch::Prefix));

        // 6. P 内仅被隐藏的 reasoning_content 变化或移除：不触发重锚，仍 Carry
        let mut reasoning_changed = base_hist.clone();
        reasoning_changed[3] = make_a1(None, Some("tu-1"));
        reasoning_changed.push(Message::User(HistoryUserMessage {
            user_input_message: UserMessage::new("u2", model).with_context(
                UserInputMessageContext::new()
                    .with_tool_results(vec![ToolResult::success("tu-1", "res-1")]),
            ),
        }));
        reasoning_changed.push(make_a1(Some("B_TAIL_SIG"), None));
        let rc_w = wrap_history(
            &serde_json::to_string(&make_request(
                reasoning_changed,
                UserInputMessage::new("u3", model),
            ))
            .unwrap(),
            WrapIntent::Carry(b1),
        )
        .unwrap()
        .unwrap();
        assert_eq!(rc_w.mode, WrapMode::Carry);
        assert_eq!(rc_w.boundary, b1);
        assert_eq!(rc_w.stats.retained, 2);
        assert!(rc_w.body.contains("B_TAIL_SIG"));

        // 7. 切点不是 user（例如 P 末尾不是 assistant，或 T 含连续 assistant / 末项为 user）：Shape 重锚
        let mut bad_prefix = vec![Message::user("u1", model)];
        let b_user_end = boundary_for(&mut bad_prefix).unwrap();
        let shape_req1 = make_request(
            vec![
                Message::user("u1", model),
                normal_assistant("a1"),
                Message::user("u2", model),
            ],
            UserInputMessage::new("u3", model),
        );
        let shape_w1 = wrap_history(
            &serde_json::to_string(&shape_req1).unwrap(),
            WrapIntent::Carry(b_user_end),
        )
        .unwrap()
        .unwrap();
        assert_eq!(shape_w1.mode, WrapMode::Reanchor(Mismatch::Shape));
        assert_eq!(shape_w1.stats.retained, 0);

        // T 含连续 assistant（同样触发 Shape）
        let mut consec_asst = base_hist.clone();
        consec_asst.push(normal_assistant("asst-first-in-tail"));
        consec_asst.push(normal_assistant("asst-second-in-tail"));
        let shape_w2 = wrap_history(
            &serde_json::to_string(&make_request(
                consec_asst,
                UserInputMessage::new("u3", model),
            ))
            .unwrap(),
            WrapIntent::Carry(b1),
        )
        .unwrap()
        .unwrap();
        assert_eq!(shape_w2.mode, WrapMode::Reanchor(Mismatch::Shape));
        assert_eq!(shape_w2.stats.retained, 0);

        // 8. 连续 user 与自动 OK 消失场景（§3.1）：第 2 轮 `U1 A1 Ux | U2` -> converter 产出 `U1 A1 Ux OK | U2`，
        //    第 3 轮 `U1 A1 Ux U2 B2 | U3` -> converter 合并 `merge(Ux,U2) B2`，自动 OK 消失，必须重锚不误切 B2
        let sessions = SessionStore::new();
        let tenant = Tenant::anonymous();
        let t2_consec = convert_to_kiro_body(
            &anthropic_request(
                vec![
                    AnthropicMessage {
                        role: "user".to_string(),
                        content: json!("U1"),
                    },
                    thinking_assistant_msg("tA", "SIG_A_CONSEC", "A1"),
                    AnthropicMessage {
                        role: "user".to_string(),
                        content: json!("Ux"),
                    },
                    AnthropicMessage {
                        role: "user".to_string(),
                        content: json!("U2"),
                    },
                ],
                None,
                None,
            ),
            &tenant,
            &sessions,
        );
        let w2_consec = wrap_history(&t2_consec, WrapIntent::Switch)
            .unwrap()
            .unwrap();
        assert_eq!(w2_consec.boundary.wrap_count, 4); // U1, A1, Ux, OK
        let t3_consec = convert_to_kiro_body(
            &anthropic_request(
                vec![
                    AnthropicMessage {
                        role: "user".to_string(),
                        content: json!("U1"),
                    },
                    thinking_assistant_msg("tA", "SIG_A_CONSEC", "A1"),
                    AnthropicMessage {
                        role: "user".to_string(),
                        content: json!("Ux"),
                    },
                    AnthropicMessage {
                        role: "user".to_string(),
                        content: json!("U2"),
                    },
                    thinking_assistant_msg("tB", "SIG_B_CONSEC", "B2"),
                    AnthropicMessage {
                        role: "user".to_string(),
                        content: json!("U3"),
                    },
                ],
                None,
                None,
            ),
            &tenant,
            &sessions,
        );
        let w3_consec = wrap_history(&t3_consec, WrapIntent::Carry(w2_consec.boundary))
            .unwrap()
            .unwrap();
        assert_eq!(w3_consec.mode, WrapMode::Reanchor(Mismatch::Prefix));
        assert_eq!(w3_consec.stats.retained, 0);
        assert!(!w3_consec.body.contains("SIG_A_CONSEC"));
        assert!(!w3_consec.body.contains("SIG_B_CONSEC"));
        assert!(!w3_consec.body.contains("<history>\n</history>"));
    }

    #[test]
    fn wrap_history_tools_and_images() {
        let model = "claude-opus-4.6";
        let mut history = system_pair(model);
        history.push(Message::user("读配置", model));

        // 并行工具调用：tu-1 (Read) 与 tu-2 (Grep)，带 JSON 字符串参数与特殊字符
        history.push(Message::Assistant(HistoryAssistantMessage {
            assistant_response_message: AssistantMessage {
                message_id: Some("mid-1".to_string()),
                content: " ".to_string(),
                tool_uses: Some(vec![
                    ToolUseEntry::new("tu-1", "Read")
                        .with_input(json!({"path": "a.json", "tag": "</history>&<b>"})),
                    ToolUseEntry::new("tu-2", "Grep")
                        .with_input(Value::String(r#"{"pattern":"port"}"#.to_string())),
                ]),
                reasoning_content: None,
            },
        }));

        // 历史工具结果反序（先 tu-2 后 tu-1），含错误状态、历史图片与两种图片占位
        let mut hist_user = UserMessage::new("再看 b.json", model)
            .with_images(vec![
                KiroImage::from_base64("png", "HIST_IMG_1"),
                KiroImage::from_base64("jpeg", "HIST_IMG_2"),
            ])
            .with_context(UserInputMessageContext::new().with_tool_results(vec![
                ToolResult::error("tu-2", "match failed"),
                ToolResult::success(
                    "tu-1",
                    "[Image 1 attached from tool_result tu-1]\n[Image omitted from tool_result tu-1: unsupported or invalid image]\n{\"port\":8080}",
                ),
            ]));
        hist_user.origin = Some("AI_EDITOR".to_string());
        history.push(Message::User(HistoryUserMessage {
            user_input_message: hist_user,
        }));

        // 尾轮工具调用，其结果在本轮 currentMessage 中返回
        history.push(Message::Assistant(HistoryAssistantMessage {
            assistant_response_message: AssistantMessage {
                message_id: Some("mid-2".to_string()),
                content: " ".to_string(),
                tool_uses: Some(vec![
                    ToolUseEntry::new("tu-3", "Read").with_input(json!({"path": "b.json"})),
                ]),
                reasoning_content: None,
            },
        }));

        let mut current_ctx =
            UserInputMessageContext::new().with_tool_results(vec![ToolResult::success(
                "tu-3",
                "[Image 1 attached from tool_result tu-3]\nport=9000",
            )]);
        current_ctx.tools = vec![sample_tool("Read"), sample_tool("Grep")];
        let current = UserInputMessage::new("比较这两个端口。", model)
            .with_context(current_ctx)
            .with_images(vec![KiroImage::from_base64("png", "CURR_IMG_B64")]);

        let mut req = make_request(history, current);
        req.conversation_state.agent_task_type = Some("spectask".to_string());
        let raw_body = serde_json::to_string(&req).unwrap();

        let wrapped = wrap_history(&raw_body, WrapIntent::Switch)
            .unwrap()
            .expect("should wrap");
        assert_eq!(wrapped.mode, WrapMode::Switch);
        assert_eq!(wrapped.stats.messages, 4);
        assert_eq!(wrapped.stats.retained, 0);
        assert_eq!(wrapped.stats.omitted_images, 2);
        assert_eq!(wrapped.stats.boundary_results, 0);
        assert_eq!(wrapped.stats.current_results, 1);

        let parsed: KiroRequest = serde_json::from_str(&wrapped.body).unwrap();
        let wrapped_text = match &parsed.conversation_state.history[2] {
            Message::User(u) => &u.user_input_message.content,
            _ => panic!("expected wrapped user message"),
        };

        // 验证并行调用参数（无双重编码，JSON Unicode 转义可解析）
        assert!(wrapped_text.contains("[Tool Call: Read]\n{\"path\":\"a.json\",\"tag\":\"\\u003c/history\\u003e\\u0026\\u003cb\\u003e\"}"));
        assert!(wrapped_text.contains("[Tool Call: Grep]\n{\"pattern\":\"port\"}"));
        let parsed_arg: Value = serde_json::from_str(
            r#"{"path":"a.json","tag":"\u003c/history\u003e\u0026\u003cb\u003e"}"#,
        )
        .unwrap();
        assert_eq!(parsed_arg["tag"], "</history>&<b>");

        // 验证反序工具结果按 ID 还原工具名，且历史附图改为 omitted，保留原有 unsupported omitted
        let grep_pos = wrapped_text
            .find("[Tool Result: Grep] [error]\nmatch failed")
            .expect("Grep error result should be present");
        let read_pos = wrapped_text
            .find("[Tool Result: Read]\n[Image omitted from tool_result tu-1]\n[Image omitted from tool_result tu-1: unsupported or invalid image]\n{\"port\":8080}")
            .expect("Read result with rewritten historical image placeholder should be present");
        assert!(grep_pos < read_pos, "应保留反序工具结果原顺序");
        assert!(wrapped_text.contains("[Historical images omitted: 2]"));
        assert!(!wrapped_text.contains("HIST_IMG_1"));
        assert!(!wrapped_text.contains("HIST_IMG_2"));
        assert!(!wrapped_text.contains("attached from tool_result tu-1"));

        // 验证本轮结果前置、无结构化残留、保留本轮图片与工具定义
        let cur = &parsed.conversation_state.current_message.user_input_message;
        assert!(cur.user_input_message_context.tool_results.is_empty());
        assert_eq!(cur.user_input_message_context.tools.len(), 2);
        assert_eq!(cur.images.len(), 1);
        assert_eq!(cur.images[0].source.bytes, "CURR_IMG_B64");
        assert_eq!(
            cur.content,
            "[Tool Result: Read]\n[Image 1 attached from tool_result tu-3]\nport=9000\n\n比较这两个端口。"
        );

        // 双 API 验收：CreateResponse 翻译结果无孤立 function_call / function_call_output / reasoning
        let cr = to_create_response_request(&wrapped.body, "spectask").unwrap();
        let cr_json: Value = serde_json::from_str(&cr.body).unwrap();
        let input = cr_json["input"].as_array().unwrap();
        let roles: Vec<&str> = input
            .iter()
            .map(|item| item["role"].as_str().unwrap())
            .collect();
        assert_eq!(roles, ["user", "assistant", "user", "assistant", "user"]);
        assert!(input.iter().all(|item| item.get("type").is_none()));
        assert!(!cr.body.contains("function_call_output"));
        assert!(!cr.body.contains("function_call"));
        assert!(!cr.body.contains("encrypted_content"));
        // 本轮图片映射到 input_image
        let last_content = input.last().unwrap()["content"].as_array().unwrap();
        assert_eq!(last_content[0]["type"], "input_text");
        assert_eq!(last_content[1]["type"], "input_image");
        assert_eq!(
            last_content[1]["image_url"],
            "data:image/png;base64,CURR_IMG_B64"
        );
        // 顶层 tools 与 reasoning（生成配置）保留
        assert_eq!(cr_json["tools"].as_array().unwrap().len(), 2);
        assert_eq!(
            cr_json["reasoning"],
            json!({ "type": "adaptive", "effort": "high", "summary": "summarized" })
        );

        // 本轮仅含 converter 占位 `(tool result above)` 时不保留多余占位
        let mut req_placeholder = req;
        req_placeholder
            .conversation_state
            .current_message
            .user_input_message
            .content = USER_TOOL_RESULT_PLACEHOLDER.to_string();
        let wrapped_ph = wrap_history(
            &serde_json::to_string(&req_placeholder).unwrap(),
            WrapIntent::Switch,
        )
        .unwrap()
        .expect("should wrap");
        let parsed_ph: KiroRequest = serde_json::from_str(&wrapped_ph.body).unwrap();
        assert_eq!(
            parsed_ph
                .conversation_state
                .current_message
                .user_input_message
                .content,
            "[Tool Result: Read]\n[Image 1 attached from tool_result tu-3]\nport=9000"
        );
    }

    #[test]
    fn wrap_history_excludes_reasoning() {
        let model = "claude-opus-4.6";
        let reasoning_text_sentinel = "SECRET_THINKING_PLAINTEXT_9911";
        let signature_sentinel = "SECRET_UPSTREAM_SIGNATURE_8822";

        let mut history = system_pair(model);
        history.push(Message::user("分析一下", model));
        history.push(Message::Assistant(HistoryAssistantMessage {
            assistant_response_message: AssistantMessage {
                message_id: Some("mid-reasoning-1".to_string()),
                content: "可见结论".to_string(),
                tool_uses: None,
                reasoning_content: Some(ReasoningContent {
                    reasoning_text: ReasoningText {
                        text: reasoning_text_sentinel.to_string(),
                        signature: signature_sentinel.to_string(),
                    },
                }),
            },
        }));
        // 仅含推理、正文为占位的 assistant 轮次：推理剥离后输出 (no visible content)
        history.push(Message::user("继续", model));
        history.push(Message::Assistant(HistoryAssistantMessage {
            assistant_response_message: AssistantMessage {
                message_id: Some("mid-reasoning-2".to_string()),
                content: " ".to_string(),
                tool_uses: None,
                reasoning_content: Some(ReasoningContent {
                    reasoning_text: ReasoningText {
                        text: "SECOND_THINKING_SECRET".to_string(),
                        signature: "SECOND_SIG_SECRET".to_string(),
                    },
                }),
            },
        }));

        let req = make_request(history, UserInputMessage::new("总结", model));
        let wrapped = wrap_history(&serde_json::to_string(&req).unwrap(), WrapIntent::Switch)
            .unwrap()
            .expect("should wrap");
        assert_eq!(wrapped.mode, WrapMode::Switch);

        assert!(!wrapped.body.contains(reasoning_text_sentinel));
        assert!(!wrapped.body.contains(signature_sentinel));
        assert!(!wrapped.body.contains("SECOND_THINKING_SECRET"));
        assert!(!wrapped.body.contains("SECOND_SIG_SECRET"));
        assert!(!wrapped.body.contains("reasoningContent"));
        assert!(!wrapped.body.contains("mid-reasoning-1"));
        assert!(wrapped.body.contains("可见结论"));
        assert!(wrapped.body.contains("(no visible content)"));

        // 顶层生成参数不受历史推理剥离影响
        let parsed: KiroRequest = serde_json::from_str(&wrapped.body).unwrap();
        assert!(parsed.additional_model_request_fields.is_some());

        let cr = to_create_response_request(&wrapped.body, "vibe").unwrap();
        assert!(!cr.body.contains(reasoning_text_sentinel));
        assert!(!cr.body.contains(signature_sentinel));
        assert!(!cr.body.contains("encrypted_content"));
    }

    #[test]
    fn wrap_history_bad_shape() {
        let secret = "SENSITIVE_PROMPT_PAYLOAD_XYZ";
        let err_json =
            wrap_history(&format!("{{invalid {secret}"), WrapIntent::Switch).unwrap_err();
        assert_eq!(err_json.to_string(), WRAP_ERROR_MSG);
        assert!(!err_json.to_string().contains(secret));

        let err_missing = wrap_history("{}", WrapIntent::Switch).unwrap_err();
        assert_eq!(err_missing.to_string(), WRAP_ERROR_MSG);

        // 无非系统历史却携带结构化本轮 toolResults：按输入契约异常中止，不透传孤立结果
        let current_with_orphan = UserInputMessage::new("hi", "claude-opus-4.6").with_context(
            UserInputMessageContext::new()
                .with_tool_results(vec![ToolResult::success("orphan-1", "data")]),
        );
        let orphan_req = make_request(system_pair("claude-opus-4.6"), current_with_orphan);
        let err_orphan = wrap_history(
            &serde_json::to_string(&orphan_req).unwrap(),
            WrapIntent::Switch,
        )
        .unwrap_err();
        assert_eq!(err_orphan.to_string(), WRAP_ERROR_MSG);

        // 空 conversationId 或 modelId 返回脱敏错误
        let empty_conv = KiroRequest {
            conversation_state: ConversationState::new("")
                .with_current_message(CurrentMessage::new(UserInputMessage::new(
                    "hi",
                    "claude-opus-4.6",
                )))
                .with_history(vec![Message::user("q", "claude-opus-4.6")]),
            profile_arn: None,
            additional_model_request_fields: None,
        };
        let err_conv = wrap_history(
            &serde_json::to_string(&empty_conv).unwrap(),
            WrapIntent::Switch,
        )
        .unwrap_err();
        assert_eq!(err_conv.to_string(), WRAP_ERROR_MSG);
    }

    #[test]
    fn boundary_for_golden_prefix_hash() {
        // 锁定 boundary_for 的域分隔符、wrap_count 小端字节与 Message JSON 紧凑序列化口径
        const GOLDEN_PREFIX_HASH: u64 = 0x65a5_c2e9_e19f_bf77;
        let make_prefix = |reasoning: Option<ReasoningContent>| {
            vec![
                Message::user("hello", "claude-opus-4.6"),
                Message::Assistant(HistoryAssistantMessage {
                    assistant_response_message: AssistantMessage {
                        message_id: Some("mid-golden-1".to_string()),
                        content: "world".to_string(),
                        tool_uses: Some(vec![
                            ToolUseEntry::new("tu-golden-1", "Read")
                                .with_input(json!({"path": "a.rs"})),
                        ]),
                        reasoning_content: reasoning,
                    },
                }),
            ]
        };

        let mut with_reasoning = make_prefix(Some(ReasoningContent {
            reasoning_text: ReasoningText {
                text: "ignored-thought".to_string(),
                signature: "ignored-sig".to_string(),
            },
        }));
        let b_with = boundary_for(&mut with_reasoning).unwrap();
        assert_eq!(b_with.wrap_count, 2);
        assert_eq!(b_with.prefix_hash, GOLDEN_PREFIX_HASH);
        match &with_reasoning[1] {
            Message::Assistant(a) => {
                assert!(a.assistant_response_message.reasoning_content.is_none())
            }
            _ => panic!("expected assistant"),
        }

        let mut without_reasoning = make_prefix(None);
        let b_without = boundary_for(&mut without_reasoning).unwrap();
        assert_eq!(b_without, b_with);
    }
}
