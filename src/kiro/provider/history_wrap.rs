//! 换号续写时将历史消息折叠为纯文本的纯转换。
//!
//! 仅当本次发送选中的凭据 ID 不同于本会话上一次完整产出响应的凭据 ID 时由 `retry.rs`
//! 按需调用：把系统提示配对之后的历史轮次渲染为 `<history>...</history>` 文本，剥离
//! 历史推理明文/签名和历史图片二进制；若本轮 `currentMessage` 携带 `toolResults`，按
//! 历史 `toolUses` 映射的工具名文本化后前置到本轮正文，同时保留本轮图片与工具定义。

use std::collections::HashMap;

use crate::kiro::affinity::RouteKeys;
use crate::kiro::model::requests::conversation::{
    HistoryAssistantMessage, Message, UserInputMessage,
};
use crate::kiro::model::requests::kiro::KiroRequest;
use crate::kiro::model::requests::tool::ToolResult;

use super::core::KiroProvider;

/// 转换失败时的固定脱敏文案（不含请求正文或 serde 细节）
pub(super) const WRAP_ERROR_MSG: &str = "failed to wrap conversation history for account switch";
/// converter 在仅含 tool_result 的 user 消息中写入的占位文本
const USER_TOOL_RESULT_PLACEHOLDER: &str = "(tool result above)";

#[derive(Debug)]
pub(super) struct WrappedRequest {
    pub(super) body: String,
    pub(super) stats: WrapStats,
    pub(super) route_keys: RouteKeys,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) struct WrapStats {
    pub(super) messages: usize,
    pub(super) chars: usize,
    pub(super) omitted_images: usize,
    pub(super) current_results: usize,
}

/// 将 Kiro 请求体中的非系统历史折叠为单对文本历史。
///
/// 返回：
/// - `Ok(None)`：无系统对以外的可包裹历史，调用方应沿用原请求体
/// - `Ok(Some(WrappedRequest))`：已生成的账号无关包裹体及统计信息
/// - `Err(_)`：请求体结构异常或校验失败，返回固定脱敏错误，调用方应中止请求
pub(super) fn wrap_history(body: &str) -> anyhow::Result<Option<WrappedRequest>> {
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
    if request.conversation_state.history.len() == keep {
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

    let messages = request.conversation_state.history.len() - keep;
    let mut tool_names = HashMap::new();
    let (wrapped_text, omitted_images) =
        render_history(&request.conversation_state.history[keep..], &mut tool_names);
    let chars = wrapped_text.chars().count();
    let current_results = prepend_current_results(
        &mut request
            .conversation_state
            .current_message
            .user_input_message,
        &tool_names,
    );

    request.conversation_state.history.truncate(keep);
    request
        .conversation_state
        .history
        .push(Message::user(wrapped_text, model_id));
    request
        .conversation_state
        .history
        .push(Message::assistant("OK"));

    let wrapped_body =
        serde_json::to_string(&request).map_err(|_| anyhow::anyhow!(WRAP_ERROR_MSG))?;
    let route_keys = KiroProvider::extract_route_keys_from_request(&wrapped_body)
        .filter(|keys| keys.conversation == original_conversation)
        .ok_or_else(|| anyhow::anyhow!(WRAP_ERROR_MSG))?;

    Ok(Some(WrappedRequest {
        body: wrapped_body,
        stats: WrapStats {
            messages,
            chars,
            omitted_images,
            current_results,
        },
        route_keys,
    }))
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

/// 渲染单条工具结果（保留本轮附图说明，供本轮 `prepend_current_results` 使用）。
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

/// 将本轮 `currentMessage` 中的结构化 `toolResults` 文本化并按原顺序前置到 `content`。
fn prepend_current_results(
    current: &mut UserInputMessage,
    names: &HashMap<String, String>,
) -> usize {
    let tool_results = std::mem::take(&mut current.user_input_message_context.tool_results);
    let count = tool_results.len();
    if count == 0 {
        return 0;
    }

    let rendered = tool_results
        .iter()
        .map(|result| render_result(result, names))
        .collect::<Vec<_>>()
        .join("\n");

    if current.content.trim().is_empty() || current.content == USER_TOOL_RESULT_PLACEHOLDER {
        current.content = rendered;
    } else {
        current.content = format!("{rendered}\n\n{}", current.content);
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
            wrap_history(&serde_json::to_string(&empty).unwrap())
                .unwrap()
                .is_none()
        );

        // 2. 仅系统对返回 None
        let only_sys = make_request(system_pair(model), UserInputMessage::new("hi", model));
        assert!(
            wrap_history(&serde_json::to_string(&only_sys).unwrap())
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

        let wrapped = wrap_history(&raw_body).unwrap().expect("should wrap");
        assert_eq!(wrapped.stats.messages, 2);
        assert_eq!(wrapped.stats.omitted_images, 0);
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
        let wrapped_no_sys = wrap_history(&no_sys_body).unwrap().expect("should wrap");
        assert_eq!(wrapped_no_sys.stats.messages, 2);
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

        let wrapped = wrap_history(&raw_body).unwrap().expect("should wrap");
        assert_eq!(wrapped.stats.messages, 4);
        assert_eq!(wrapped.stats.omitted_images, 2);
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
        let wrapped_ph = wrap_history(&serde_json::to_string(&req_placeholder).unwrap())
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
        let wrapped = wrap_history(&serde_json::to_string(&req).unwrap())
            .unwrap()
            .expect("should wrap");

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
        let err_json = wrap_history(&format!("{{invalid {secret}")).unwrap_err();
        assert_eq!(err_json.to_string(), WRAP_ERROR_MSG);
        assert!(!err_json.to_string().contains(secret));

        let err_missing = wrap_history("{}").unwrap_err();
        assert_eq!(err_missing.to_string(), WRAP_ERROR_MSG);

        // 无非系统历史却携带结构化本轮 toolResults：按输入契约异常中止，不透传孤立结果
        let current_with_orphan = UserInputMessage::new("hi", "claude-opus-4.6").with_context(
            UserInputMessageContext::new()
                .with_tool_results(vec![ToolResult::success("orphan-1", "data")]),
        );
        let orphan_req = make_request(system_pair("claude-opus-4.6"), current_with_orphan);
        let err_orphan = wrap_history(&serde_json::to_string(&orphan_req).unwrap()).unwrap_err();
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
        let err_conv = wrap_history(&serde_json::to_string(&empty_conv).unwrap()).unwrap_err();
        assert_eq!(err_conv.to_string(), WRAP_ERROR_MSG);
    }
}
