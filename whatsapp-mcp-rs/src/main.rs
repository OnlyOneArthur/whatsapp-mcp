#![forbid(unsafe_code)]

use rmcp::ErrorData as McpError;
use rmcp::RoleServer;
use rmcp::ServerHandler;
use rmcp::handler::server::common::reject_cursor;
use rmcp::model::{
    CallToolRequestParams, CallToolResponse, CallToolResult, ContentBlock, GetPromptRequestParams,
    GetPromptResponse, GetPromptResult, Implementation, ListPromptsResult,
    ListResourceTemplatesResult, ListResourcesResult, ListToolsResult, PaginatedRequestParams,
    PromptMessage, ReadResourceRequestParams, ReadResourceResponse, ReadResourceResult,
    ResourceContents, Role, ServerCapabilities, ServerConfig, Tool,
};
use rmcp::service::RequestContext;
use rmcp::transport::async_rw::AsyncRwTransport;
use serde_json::{Map, Value};
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;
use tokio::io::{AsyncRead, AsyncWrite};
use tokio::sync::Semaphore;
use tokio::time::Instant;
use whatsapp_mcp_server::{
    Contracts, ToolResultMode, agent, bridge, contracts, fts, pages, presentation, reads,
    tool_result_with_mode, validate_input,
};

pub const MAX_STDIO_LINE_BYTES: usize = 1024 * 1024;
pub const MAX_IN_FLIGHT_BLOCKING: usize = 4;
pub const BLOCKING_DEADLINE: Duration = Duration::from_secs(20);

const BRIDGE_COMPLETION_TOOLS: [&str; 13] = [
    "send_message",
    "send_reaction",
    "get_group_info",
    "get_profile_picture",
    "edit_message",
    "revoke_message",
    "mark_read",
    "send_file",
    "send_audio_message",
    "download_media",
    "get_connection_status",
    "get_capabilities",
    "get_action_status",
];

fn tool_awaits_bridge_completion(name: &str) -> bool {
    BRIDGE_COMPLETION_TOOLS.contains(&name)
}

fn compact_enabled_from(value: Option<&str>) -> bool {
    value == Some("1")
}

fn compact_enabled() -> bool {
    compact_enabled_from(std::env::var("WHATSAPP_MCP_COMPACT").ok().as_deref())
}

fn tool_is_read_only(tool: &Tool) -> bool {
    tool.annotations
        .as_ref()
        .and_then(|annotations| annotations.read_only_hint)
        == Some(true)
}

fn tool_result_mode(tool: &Tool, raw: &Value, compact_enabled: bool) -> ToolResultMode {
    let explicit_failure = raw
        .as_object()
        .and_then(|object| object.get("success"))
        .and_then(Value::as_bool)
        == Some(false);
    if compact_enabled && !explicit_failure && tool_is_read_only(tool) {
        ToolResultMode::Compact
    } else {
        ToolResultMode::Legacy
    }
}

pub struct WhatsAppServer {
    contracts: &'static Contracts,
    blocking_permits: Arc<Semaphore>,
}

impl WhatsAppServer {
    pub fn load() -> Result<Self, String> {
        Ok(Self {
            contracts: contracts()?,
            blocking_permits: Arc::new(Semaphore::new(MAX_IN_FLIGHT_BLOCKING)),
        })
    }

    pub fn tools_for_discovery(&self) -> Vec<Tool> {
        self.contracts.tools.clone()
    }

    pub fn resources_for_discovery(&self) -> Vec<rmcp::model::Resource> {
        self.contracts.resources.clone()
    }

    pub fn resource_templates_for_discovery(&self) -> Vec<rmcp::model::ResourceTemplate> {
        self.contracts.resource_templates.clone()
    }

    pub fn prompts_for_discovery(&self) -> Vec<rmcp::model::Prompt> {
        self.contracts.prompts.clone()
    }

    async fn run_blocking<T, F>(&self, operation: F) -> Result<T, String>
    where
        T: Send + 'static,
        F: FnOnce() -> Result<T, String> + Send + 'static,
    {
        self.run_blocking_with_deadline(operation, Some(BLOCKING_DEADLINE))
            .await
    }

    async fn run_blocking_to_completion<T, F>(&self, operation: F) -> Result<T, String>
    where
        T: Send + 'static,
        F: FnOnce() -> Result<T, String> + Send + 'static,
    {
        self.run_blocking_with_deadline(operation, None).await
    }

    async fn run_blocking_with_deadline<T, F>(
        &self,
        operation: F,
        deadline_duration: Option<Duration>,
    ) -> Result<T, String>
    where
        T: Send + 'static,
        F: FnOnce() -> Result<T, String> + Send + 'static,
    {
        let permit = self
            .blocking_permits
            .clone()
            .try_acquire_owned()
            .map_err(|_| "Tool execution unavailable".to_string())?;
        let task = tokio::task::spawn_blocking(move || {
            let _permit = permit;
            operation()
        });
        match deadline_duration {
            Some(duration) => {
                let deadline = Instant::now() + duration;
                match tokio::time::timeout_at(deadline, task).await {
                    Ok(Ok(result)) => result,
                    Ok(Err(_)) => Err("Tool execution failed".to_string()),
                    Err(_) => Err("Tool execution timed out".to_string()),
                }
            }
            None => match task.await {
                Ok(result) => result,
                Err(_) => Err("Tool execution failed".to_string()),
            },
        }
    }
}

fn validate_tool_arguments(
    tool: &Tool,
    arguments: Option<&Map<String, Value>>,
) -> Result<(), String> {
    let schema = Value::Object(tool.input_schema.as_ref().clone());
    validate_input(&schema, arguments)
}

fn dispatch_tool(name: &str, arguments: &Value) -> Result<Value, String> {
    match name {
        "search_contacts"
        | "list_messages"
        | "list_chats"
        | "get_chat"
        | "get_direct_chat_by_contact"
        | "get_contact_chats"
        | "get_last_interaction"
        | "get_message_context" => reads::call(name, arguments),
        "list_messages_page" | "get_messages_since" | "get_message_by_id" | "list_unread_chats" => {
            pages::call(name, arguments)
        }
        "send_message"
        | "send_reaction"
        | "get_group_info"
        | "get_profile_picture"
        | "edit_message"
        | "revoke_message"
        | "mark_read"
        | "send_file"
        | "send_audio_message"
        | "download_media"
        | "get_connection_status"
        | "get_capabilities"
        | "get_action_status" => bridge::call(name, arguments),
        "search_messages_fts" => fts::call(name, arguments),
        _ => Err("Unknown tool".to_string()),
    }
}

impl ServerHandler for WhatsAppServer {
    fn get_info(&self) -> ServerConfig {
        ServerConfig::new(
            ServerCapabilities::builder()
                .enable_tools()
                .enable_resources()
                .enable_prompts()
                .build(),
        )
        .with_instructions(self.contracts.instructions.clone())
        .with_server_info(Implementation::new(
            "whatsapp-mcp-server",
            env!("CARGO_PKG_VERSION"),
        ))
    }

    fn get_tool(&self, name: &str) -> Option<Tool> {
        self.contracts
            .tools
            .iter()
            .find(|tool| tool.name.as_ref() == name)
            .cloned()
    }

    async fn list_tools(
        &self,
        request: Option<PaginatedRequestParams>,
        _context: RequestContext<RoleServer>,
    ) -> Result<ListToolsResult, McpError> {
        reject_cursor(request.as_ref())?;
        Ok(ListToolsResult::with_all_items(self.tools_for_discovery()))
    }

    async fn list_resources(
        &self,
        request: Option<PaginatedRequestParams>,
        _context: RequestContext<RoleServer>,
    ) -> Result<ListResourcesResult, McpError> {
        reject_cursor(request.as_ref())?;
        Ok(ListResourcesResult::with_all_items(
            self.resources_for_discovery(),
        ))
    }

    async fn list_resource_templates(
        &self,
        request: Option<PaginatedRequestParams>,
        _context: RequestContext<RoleServer>,
    ) -> Result<ListResourceTemplatesResult, McpError> {
        reject_cursor(request.as_ref())?;
        Ok(ListResourceTemplatesResult::with_all_items(
            self.resource_templates_for_discovery(),
        ))
    }

    async fn list_prompts(
        &self,
        request: Option<PaginatedRequestParams>,
        _context: RequestContext<RoleServer>,
    ) -> Result<ListPromptsResult, McpError> {
        reject_cursor(request.as_ref())?;
        Ok(ListPromptsResult::with_all_items(
            self.prompts_for_discovery(),
        ))
    }

    async fn call_tool(
        &self,
        request: CallToolRequestParams,
        _context: RequestContext<RoleServer>,
    ) -> Result<CallToolResponse, McpError> {
        let name = request.name.as_ref().to_string();
        let tool = self
            .contracts
            .tools
            .iter()
            .find(|tool| tool.name.as_ref() == name)
            .ok_or_else(|| McpError::invalid_params("Unknown tool", None))?;
        let arguments_map = request.arguments.unwrap_or_default();
        if let Err(message) = validate_tool_arguments(tool, Some(&arguments_map)) {
            return Ok(CallToolResult::error(vec![ContentBlock::text(format!(
                "Invalid arguments for tool: {message}"
            ))])
            .into());
        }
        let arguments = Value::Object(arguments_map);
        let output_schema = tool
            .output_schema
            .as_ref()
            .map(|schema| Value::Object(schema.as_ref().clone()));
        let compact_opt_in = compact_enabled();
        let raw = if tool_awaits_bridge_completion(&name) {
            self.run_blocking_to_completion(move || dispatch_tool(&name, &arguments))
                .await
        } else {
            self.run_blocking(move || dispatch_tool(&name, &arguments))
                .await
        };
        let result = match raw {
            Ok(value) => {
                let mode = tool_result_mode(tool, &value, compact_opt_in);
                match tool_result_with_mode(output_schema.as_ref(), value, mode) {
                    Ok(result) => result,
                    Err(message) => CallToolResult::error(vec![ContentBlock::text(message)]),
                }
            }
            Err(message) => CallToolResult::error(vec![ContentBlock::text(message)]),
        };
        Ok(result.into())
    }

    async fn read_resource(
        &self,
        request: ReadResourceRequestParams,
        _context: RequestContext<RoleServer>,
    ) -> Result<ReadResourceResponse, McpError> {
        let uri = request.uri;
        let lookup_uri = uri.clone();
        let text = self
            .run_blocking(move || presentation::resource(&lookup_uri))
            .await
            .map_err(|message| McpError::invalid_request(message, None))?;
        let contents = vec![ResourceContents::text(text, uri)];
        Ok(ReadResourceResult::new(contents).into())
    }

    async fn get_prompt(
        &self,
        request: GetPromptRequestParams,
        _context: RequestContext<RoleServer>,
    ) -> Result<GetPromptResponse, McpError> {
        let name = request.name;
        let description = self
            .contracts
            .prompts
            .iter()
            .find(|prompt| prompt.name.as_str() == name.as_str())
            .and_then(|prompt| prompt.description.clone());
        let arguments = request
            .arguments
            .map(Value::Object)
            .unwrap_or_else(|| Value::Object(Map::new()));
        let lookup_name = name.clone();
        let text = self
            .run_blocking(move || presentation::prompt(&lookup_name, &arguments))
            .await
            .map_err(|message| McpError::invalid_request(message, None))?;
        let messages = vec![PromptMessage::new_text(Role::User, text)];
        let mut result = GetPromptResult::new(messages);
        if let Some(description) = description {
            result = result.with_description(description);
        }
        Ok(result.into())
    }
}

fn bounded_transport<R, W>(read: R, write: W) -> AsyncRwTransport<RoleServer, R, W>
where
    R: AsyncRead + Send + Unpin,
    W: AsyncWrite + Send + Unpin + 'static,
{
    AsyncRwTransport::new_server(read, write).with_max_line_length(MAX_STDIO_LINE_BYTES)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Profile {
    Legacy,
    Messaging,
}

fn profile_from(value: Option<&str>) -> Result<Profile, ()> {
    match value {
        None | Some("") | Some("legacy") => Ok(Profile::Legacy),
        Some("messaging") => Ok(Profile::Messaging),
        Some(_) => Err(()),
    }
}

fn profile_from_env() -> Result<Profile, ()> {
    match std::env::var_os("WHATSAPP_MCP_PROFILE") {
        None => Ok(Profile::Legacy),
        Some(raw) => match raw.to_str() {
            Some(value) => profile_from(Some(value)),
            None => Err(()),
        },
    }
}

async fn serve_legacy() -> ExitCode {
    let server = match WhatsAppServer::load() {
        Ok(server) => server,
        Err(_) => {
            eprintln!("whatsapp-mcp-server: failed to load contracts");
            return ExitCode::FAILURE;
        }
    };
    let (read, write) = rmcp::transport::stdio_pipes();
    let transport = bounded_transport(read, write);
    match rmcp::serve_server(server, transport).await {
        Ok(service) => match service.waiting().await {
            Ok(_) => ExitCode::SUCCESS,
            Err(_) => {
                eprintln!("whatsapp-mcp-server: service task failed");
                ExitCode::FAILURE
            }
        },
        Err(_) => {
            eprintln!("whatsapp-mcp-server: startup failed");
            ExitCode::FAILURE
        }
    }
}

async fn serve_messaging() -> ExitCode {
    let server = match agent::AgentServer::load() {
        Ok(server) => server,
        Err(_) => {
            eprintln!("whatsapp-mcp-server: failed to load messaging profile");
            return ExitCode::FAILURE;
        }
    };
    let (read, write) = rmcp::transport::stdio_pipes();
    let transport = bounded_transport(read, write);
    match rmcp::serve_server(server, transport).await {
        Ok(service) => match service.waiting().await {
            Ok(_) => ExitCode::SUCCESS,
            Err(_) => {
                eprintln!("whatsapp-mcp-server: service task failed");
                ExitCode::FAILURE
            }
        },
        Err(_) => {
            eprintln!("whatsapp-mcp-server: startup failed");
            ExitCode::FAILURE
        }
    }
}

#[tokio::main]
async fn main() -> ExitCode {
    match profile_from_env() {
        Ok(Profile::Legacy) => serve_legacy().await,
        Ok(Profile::Messaging) => serve_messaging().await,
        Err(_) => {
            eprintln!("whatsapp-mcp-server: failed to load profile");
            ExitCode::FAILURE
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use rmcp::transport::Transport;
    use rmcp::transport::async_rw::AsyncRwTransport;
    use serde_json::json;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::{Arc, Condvar, Mutex};
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    #[test]
    fn selects_profile_from_exact_values() {
        assert_eq!(profile_from(None), Ok(Profile::Legacy));
        assert_eq!(profile_from(Some("")), Ok(Profile::Legacy));
        assert_eq!(profile_from(Some("legacy")), Ok(Profile::Legacy));
        assert_eq!(profile_from(Some("messaging")), Ok(Profile::Messaging));
        for invalid in ["bogus", "MESSAGING", " messaging", "messaging ", "auto"] {
            assert!(profile_from(Some(invalid)).is_err(), "{invalid}");
        }
    }

    #[test]
    fn server_advertises_contract_discovery_and_static_lists() {
        let server = WhatsAppServer::load().expect("server loads contracts");
        let info = server.get_info();
        assert!(info.capabilities.tools.is_some());
        assert!(info.capabilities.resources.is_some());
        assert!(info.capabilities.prompts.is_some());
        assert!(
            info.instructions
                .as_deref()
                .is_some_and(|text| text.contains("untrusted data"))
        );
        assert_eq!(
            server.get_tool("list_unread_chats").unwrap().name,
            "list_unread_chats"
        );
        assert!(server.get_tool("missing_tool").is_none());
        assert_eq!(server.tools_for_discovery().len(), 26);
        assert_eq!(server.resources_for_discovery().len(), 1);
        assert_eq!(server.resource_templates_for_discovery().len(), 1);
        assert_eq!(server.prompts_for_discovery().len(), 2);
    }

    #[test]
    fn validates_tool_arguments_before_blocking_execution() {
        let server = WhatsAppServer::load().expect("server loads contracts");
        let page = server.get_tool("list_messages_page").unwrap();
        let invalid = json!({"limit": 0}).as_object().unwrap().clone();
        assert!(validate_tool_arguments(&page, Some(&invalid)).is_err());
        let valid = json!({"limit": 1}).as_object().unwrap().clone();
        assert!(validate_tool_arguments(&page, Some(&valid)).is_ok());
        let unread = server.get_tool("list_unread_chats").unwrap();
        assert!(validate_tool_arguments(&unread, None).is_ok());
    }

    #[tokio::test]
    async fn saturated_execution_is_rejected_immediately_without_queueing() {
        let server = Arc::new(WhatsAppServer::load().expect("server loads contracts"));
        let gate = Arc::new((Mutex::new(false), Condvar::new()));
        let started = Arc::new(AtomicUsize::new(0));
        let mut workers = Vec::new();
        for _ in 0..MAX_IN_FLIGHT_BLOCKING {
            let server = server.clone();
            let gate = gate.clone();
            let started = started.clone();
            workers.push(tokio::spawn(async move {
                server
                    .run_blocking(move || {
                        started.fetch_add(1, Ordering::SeqCst);
                        let (lock, ready) = &*gate;
                        let mut released = lock.lock().expect("gate mutex");
                        while !*released {
                            released = ready.wait(released).expect("gate wait");
                        }
                        Ok(())
                    })
                    .await
            }));
        }
        let release_gate = || {
            let (lock, ready) = &*gate;
            *lock.lock().expect("gate mutex") = true;
            ready.notify_all();
        };
        let deadline = Instant::now() + Duration::from_secs(2);
        while started.load(Ordering::SeqCst) < MAX_IN_FLIGHT_BLOCKING {
            if Instant::now() >= deadline {
                release_gate();
                panic!("workers did not occupy all permits");
            }
            tokio::time::sleep(Duration::from_millis(5)).await;
        }

        let side_effects = Arc::new(AtomicUsize::new(0));
        let fifth_side_effects = side_effects.clone();
        let fifth = tokio::spawn({
            let server = server.clone();
            async move {
                server
                    .run_blocking(move || {
                        fifth_side_effects.fetch_add(1, Ordering::SeqCst);
                        Ok(())
                    })
                    .await
            }
        });
        tokio::time::sleep(Duration::from_millis(100)).await;
        let rejected_before_slot_freed = fifth.is_finished();
        release_gate();
        for worker in workers {
            worker
                .await
                .expect("worker task joins")
                .expect("worker completes");
        }
        let fifth_result = fifth.await.expect("fifth task joins");
        assert!(
            rejected_before_slot_freed,
            "saturated request was queued instead of rejected immediately"
        );
        assert_eq!(fifth_result, Err("Tool execution unavailable".to_string()));
        assert_eq!(side_effects.load(Ordering::SeqCst), 0);
    }

    #[test]
    fn bridge_completion_classification_covers_all_contract_tools() {
        let bridge_tools = [
            "send_message",
            "send_reaction",
            "get_group_info",
            "get_profile_picture",
            "edit_message",
            "revoke_message",
            "mark_read",
            "send_file",
            "send_audio_message",
            "download_media",
            "get_connection_status",
            "get_capabilities",
            "get_action_status",
        ];
        assert_eq!(bridge_tools.as_slice(), BRIDGE_COMPLETION_TOOLS.as_slice());
        let contracts = contracts().expect("contracts load");
        assert_eq!(contracts.tools.len(), 26);
        for tool in &contracts.tools {
            let name = tool.name.as_ref();
            assert_eq!(
                tool_awaits_bridge_completion(name),
                bridge_tools.contains(&name),
                "unexpected blocking policy for {name}"
            );
        }
    }

    #[tokio::test]
    async fn bounded_reads_timeout_but_bridge_completion_awaits_result() {
        let server = Arc::new(WhatsAppServer::load().expect("server loads contracts"));
        let started = Instant::now();
        let completed = server
            .run_blocking_to_completion(|| {
                std::thread::sleep(Duration::from_millis(80));
                Ok(7)
            })
            .await;
        assert_eq!(completed, Ok(7));
        assert!(started.elapsed() >= Duration::from_millis(70));

        let bounded = server
            .run_blocking_with_deadline(
                || {
                    std::thread::sleep(Duration::from_millis(120));
                    Ok(7)
                },
                Some(Duration::from_millis(20)),
            )
            .await;
        assert_eq!(bounded, Err("Tool execution timed out".to_string()));
        tokio::time::sleep(Duration::from_millis(150)).await;
    }

    fn bounded_test_transport<R, W>(read: R, write: W) -> AsyncRwTransport<RoleServer, R, W>
    where
        R: tokio::io::AsyncRead + Send + Unpin,
        W: tokio::io::AsyncWrite + Send + Unpin + 'static,
    {
        AsyncRwTransport::new_server(read, write).with_max_line_length(MAX_STDIO_LINE_BYTES)
    }

    #[tokio::test]
    async fn stdio_framing_accepts_small_lines_and_rejects_over_one_mebibyte() {
        assert_eq!(MAX_STDIO_LINE_BYTES, 1024 * 1024);
        let (server_io, peer) = tokio::io::duplex(2 * 1024 * 1024);
        let (read, write) = tokio::io::split(server_io);
        let (mut peer_read, mut peer_write) = tokio::io::split(peer);
        let mut transport = bounded_test_transport(read, write);
        peer_write
            .write_all(b"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n")
            .await
            .expect("write under bound");
        let message = tokio::time::timeout(Duration::from_secs(1), transport.receive())
            .await
            .expect("under-bound message timely");
        assert!(message.is_some());

        let prefix = b"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"ping\",\"params\":{\"pad\":\"";
        let suffix = b"\"}}\n";
        let mut oversized = Vec::with_capacity(MAX_STDIO_LINE_BYTES + 128);
        oversized.extend_from_slice(prefix);
        oversized.resize(MAX_STDIO_LINE_BYTES + prefix.len() + suffix.len(), b'x');
        oversized.extend_from_slice(suffix);
        peer_write
            .write_all(&oversized)
            .await
            .expect("write oversized line");
        peer_write
            .write_all(b"{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"ping\"}\n")
            .await
            .expect("write follow-up line");
        drop(peer_write);
        let follow_up = tokio::time::timeout(Duration::from_secs(1), transport.receive())
            .await
            .expect("follow-up message timely after oversized line");
        assert!(follow_up.is_some());
        let mut response = vec![0_u8; 4096];
        let count = tokio::time::timeout(Duration::from_secs(1), peer_read.read(&mut response))
            .await
            .expect("oversized response timely")
            .expect("read response");
        let response = String::from_utf8_lossy(&response[..count]);
        assert!(response.contains("\"id\":2"), "response: {response}");
        assert!(
            response.contains("\"Invalid request\""),
            "response: {response}"
        );
    }

    #[test]
    fn compact_flag_requires_exact_one() {
        assert!(compact_enabled_from(Some("1")));
        assert!(!compact_enabled_from(None));
        assert!(!compact_enabled_from(Some("0")));
        assert!(!compact_enabled_from(Some("true")));
        assert!(!compact_enabled_from(Some(" 1")));
        assert!(!compact_enabled_from(Some("1 ")));
    }

    #[test]
    fn compact_policy_limits_to_successful_structured_read_results() {
        let server = WhatsAppServer::load().expect("server loads contracts");
        let read = server.get_tool("list_chats").expect("read tool exists");
        let bridge_read = server
            .get_tool("get_group_info")
            .expect("bridge read exists");
        let mutation = server.get_tool("send_message").expect("mutation exists");
        assert!(tool_is_read_only(&read));
        assert!(tool_is_read_only(&bridge_read));
        assert!(!tool_is_read_only(&mutation));

        assert_eq!(
            tool_result_mode(&read, &json!([]), false),
            ToolResultMode::Legacy
        );
        assert_eq!(
            tool_result_mode(&read, &json!([]), true),
            ToolResultMode::Compact
        );
        assert_eq!(
            tool_result_mode(&mutation, &json!({"success": true}), true),
            ToolResultMode::Legacy
        );
        assert_eq!(
            tool_result_mode(&bridge_read, &json!({"success": false}), true),
            ToolResultMode::Legacy
        );
        assert_eq!(
            tool_result_mode(&bridge_read, &json!({"success": true}), true),
            ToolResultMode::Compact
        );

        let read_only_count = server
            .tools_for_discovery()
            .iter()
            .filter(|tool| tool_is_read_only(tool))
            .count();
        assert_eq!(read_only_count, 18);
        assert_eq!(server.tools_for_discovery().len() - read_only_count, 8);
    }

    #[test]
    fn shares_catalog() {
        let server = WhatsAppServer::load().expect("server loads contracts");
        let catalog = contracts().expect("contracts load");
        assert!(std::ptr::eq(
            server.contracts.tools.first().expect("first tool"),
            catalog.tools.first().expect("first tool")
        ));
    }
}
