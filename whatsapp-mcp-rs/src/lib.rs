#![forbid(unsafe_code)]

pub mod agent;
pub mod bridge;
pub mod fts;
pub mod pages;
pub mod presentation;
pub mod reads;

use regex::Regex;
use rmcp::model::{CallToolResult, ContentBlock, Prompt, Resource, ResourceTemplate, Tool};
use serde::Deserialize;
use serde_json::{Map, Value};
use std::sync::OnceLock;

pub const CONTRACTS_JSON: &str = include_str!("../contracts.json");
pub const MAX_RESULT_BYTES: usize = 64 * 1024;

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Contracts {
    pub tools: Vec<Tool>,
    pub resources: Vec<Resource>,
    pub resource_templates: Vec<ResourceTemplate>,
    pub prompts: Vec<Prompt>,
    pub instructions: String,
}

static CONTRACTS: OnceLock<Result<Contracts, String>> = OnceLock::new();

pub fn contracts() -> Result<&'static Contracts, String> {
    match CONTRACTS.get_or_init(load_contracts) {
        Ok(contracts) => Ok(contracts),
        Err(error) => Err(error.clone()),
    }
}

pub fn load_contracts() -> Result<Contracts, String> {
    let contracts: Contracts = serde_json::from_str(CONTRACTS_JSON)
        .map_err(|_| "Unable to parse tool contracts".to_string())?;
    if contracts.tools.is_empty()
        || contracts.resources.is_empty()
        || contracts.resource_templates.is_empty()
        || contracts.prompts.is_empty()
    {
        return Err("Contract discovery data is incomplete".to_string());
    }
    Ok(contracts)
}

pub fn validate_input(
    schema: &Value,
    arguments: Option<&Map<String, Value>>,
) -> Result<(), String> {
    let empty = Map::new();
    let arguments = arguments.unwrap_or(&empty);
    validate_value(schema, &Value::Object(arguments.clone()), "arguments")
}

fn invalid_argument(field: &str) -> String {
    format!("Invalid argument: {field}")
}

fn invalid_schema() -> String {
    "Invalid input schema".to_string()
}

fn integer_value(value: &Value) -> Option<i128> {
    value
        .as_i64()
        .map(i128::from)
        .or_else(|| value.as_u64().map(i128::from))
}

fn integer_bound(value: Option<&Value>) -> Result<Option<i128>, String> {
    match value {
        None => Ok(None),
        Some(Value::Number(number)) => number
            .as_i64()
            .map(i128::from)
            .or_else(|| number.as_u64().map(i128::from))
            .map(Some)
            .ok_or_else(invalid_schema),
        Some(_) => Err(invalid_schema()),
    }
}

fn unsigned_bound(value: Option<&Value>) -> Result<Option<u64>, String> {
    match value {
        None => Ok(None),
        Some(Value::Number(number)) => number.as_u64().map(Some).ok_or_else(invalid_schema),
        Some(_) => Err(invalid_schema()),
    }
}

fn matches_type(kind: &str, value: &Value) -> bool {
    match kind {
        "null" => value.is_null(),
        "boolean" => value.is_boolean(),
        "integer" => integer_value(value).is_some(),
        "number" => value.is_number(),
        "string" => value.is_string(),
        "array" => value.is_array(),
        "object" => value.is_object(),
        _ => false,
    }
}

fn validate_value(schema: &Value, value: &Value, field: &str) -> Result<(), String> {
    let schema = schema.as_object().ok_or_else(invalid_schema)?;

    if let Some(any_of) = schema.get("anyOf") {
        let options = any_of.as_array().ok_or_else(invalid_schema)?;
        if options.is_empty() {
            return Err(invalid_schema());
        }
        if options
            .iter()
            .any(|candidate| validate_value(candidate, value, field).is_ok())
        {
            return Ok(());
        }
        return Err(invalid_argument(field));
    }

    if let Some(expected) = schema.get("const")
        && value != expected
    {
        return Err(invalid_argument(field));
    }

    if let Some(options) = schema.get("enum") {
        let options = options.as_array().ok_or_else(invalid_schema)?;
        if !options.iter().any(|option| option == value) {
            return Err(invalid_argument(field));
        }
    }

    if let Some(kind) = schema.get("type") {
        let matches = match kind {
            Value::String(kind) => matches_type(kind, value),
            Value::Array(kinds) => kinds
                .iter()
                .filter_map(Value::as_str)
                .any(|kind| matches_type(kind, value)),
            _ => return Err(invalid_schema()),
        };
        if !matches {
            return Err(invalid_argument(field));
        }
    }

    if let Some(text) = value.as_str() {
        let length = text.chars().count() as u64;
        if let Some(minimum) = unsigned_bound(schema.get("minLength"))?
            && length < minimum
        {
            return Err(invalid_argument(field));
        }
        if let Some(maximum) = unsigned_bound(schema.get("maxLength"))?
            && length > maximum
        {
            return Err(invalid_argument(field));
        }
        if let Some(pattern) = schema.get("pattern") {
            let pattern = pattern.as_str().ok_or_else(invalid_schema)?;
            let regex = Regex::new(pattern).map_err(|_| invalid_schema())?;
            if !regex.is_match(text) {
                return Err(invalid_argument(field));
            }
        }
    }

    if let Some(number) = integer_value(value) {
        if let Some(minimum) = integer_bound(schema.get("minimum"))?
            && number < minimum
        {
            return Err(invalid_argument(field));
        }
        if let Some(maximum) = integer_bound(schema.get("maximum"))?
            && number > maximum
        {
            return Err(invalid_argument(field));
        }
    }

    if let Some(items) = value.as_array() {
        let length = items.len() as u64;
        if let Some(minimum) = unsigned_bound(schema.get("minItems"))?
            && length < minimum
        {
            return Err(invalid_argument(field));
        }
        if let Some(maximum) = unsigned_bound(schema.get("maxItems"))?
            && length > maximum
        {
            return Err(invalid_argument(field));
        }
        if let Some(item_schema) = schema.get("items") {
            for item in items {
                validate_value(item_schema, item, field)?;
            }
        }
    }

    if let Some(object) = value.as_object() {
        if let Some(required) = schema.get("required") {
            let required = required.as_array().ok_or_else(invalid_schema)?;
            for name in required {
                let name = name.as_str().ok_or_else(invalid_schema)?;
                if !object.contains_key(name) {
                    return Err(format!("Missing required argument: {name}"));
                }
            }
        }
        let properties = match schema.get("properties") {
            Some(properties) => Some(properties.as_object().ok_or_else(invalid_schema)?),
            None => None,
        };
        if let Some(properties) = properties {
            for (name, property_schema) in properties {
                if let Some(property_value) = object.get(name) {
                    validate_value(property_schema, property_value, name)?;
                }
            }
            if schema.get("additionalProperties") == Some(&Value::Bool(false)) {
                for name in object.keys() {
                    if !properties.contains_key(name) {
                        return Err(format!("Unexpected argument: {name}"));
                    }
                }
            }
        }
    }

    Ok(())
}

fn legacy_content(raw: &Value) -> Result<Vec<ContentBlock>, String> {
    match raw {
        Value::Null => Ok(Vec::new()),
        Value::String(text) => Ok(vec![ContentBlock::text(text.clone())]),
        Value::Array(items) => items
            .iter()
            .map(|item| {
                serde_json::to_string(item)
                    .map(ContentBlock::text)
                    .map_err(|_| "Unable to encode result".to_string())
            })
            .collect(),
        other => serde_json::to_string(other)
            .map(ContentBlock::text)
            .map(|block| vec![block])
            .map_err(|_| "Unable to encode result".to_string()),
    }
}

fn resolve_schema<'a>(root: &'a Value, mut schema: &'a Value) -> &'a Value {
    for _ in 0..32 {
        let Some(reference) = schema.get("$ref").and_then(Value::as_str) else {
            break;
        };
        let Some(name) = reference.strip_prefix("#/$defs/") else {
            break;
        };
        let Some(resolved) = root
            .get("$defs")
            .and_then(Value::as_object)
            .and_then(|defs| defs.get(name))
        else {
            break;
        };
        schema = resolved;
    }
    schema
}

fn schema_matches_type(schema: &Value, value: &Value) -> bool {
    match schema.get("type") {
        Some(Value::String(kind)) => matches_type(kind, value),
        Some(Value::Array(kinds)) => kinds
            .iter()
            .filter_map(Value::as_str)
            .any(|kind| matches_type(kind, value)),
        Some(_) => false,
        None => {
            (value.is_object() && schema.get("properties").is_some())
                || (value.is_array() && schema.get("items").is_some())
        }
    }
}

fn apply_schema_defaults(root: &Value, schema: &Value, value: &mut Value) {
    if value.is_null() {
        return;
    }
    let schema = resolve_schema(root, schema);
    if let Some(options) = schema.get("anyOf").and_then(Value::as_array) {
        for option in options {
            let resolved = resolve_schema(root, option);
            if schema_matches_type(resolved, value) {
                apply_schema_defaults(root, resolved, value);
                return;
            }
        }
        return;
    }
    match value {
        Value::Object(object) => {
            if let Some(properties) = schema.get("properties").and_then(Value::as_object) {
                for (name, property_schema) in properties {
                    if let Some(existing) = object.get_mut(name) {
                        apply_schema_defaults(root, property_schema, existing);
                    } else if let Some(default) = property_schema.get("default") {
                        let mut filled = default.clone();
                        apply_schema_defaults(root, property_schema, &mut filled);
                        object.insert(name.clone(), filled);
                    }
                }
            }
        }
        Value::Array(items) => {
            if let Some(item_schema) = schema.get("items") {
                for item in items {
                    apply_schema_defaults(root, item_schema, item);
                }
            }
        }
        _ => {}
    }
}

struct ResultSizeWriter {
    bytes: usize,
    exceeded: bool,
}

impl std::io::Write for ResultSizeWriter {
    fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
        let total = self
            .bytes
            .checked_add(buf.len())
            .filter(|total| *total <= MAX_RESULT_BYTES);
        let Some(total) = total else {
            self.exceeded = true;
            return Err(std::io::Error::other("result exceeds size limit"));
        };
        self.bytes = total;
        Ok(buf.len())
    }

    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

#[doc(hidden)]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ToolResultMode {
    Legacy,
    Compact,
}

pub fn tool_result(output_schema: Option<&Value>, raw: Value) -> Result<CallToolResult, String> {
    tool_result_with_mode(output_schema, raw, ToolResultMode::Legacy)
}

#[doc(hidden)]
pub fn tool_result_with_mode(
    output_schema: Option<&Value>,
    raw: Value,
    mode: ToolResultMode,
) -> Result<CallToolResult, String> {
    let content = match mode {
        ToolResultMode::Legacy => legacy_content(&raw)?,
        ToolResultMode::Compact => Vec::new(),
    };
    let wraps_result = output_schema
        .and_then(|schema| schema.get("properties"))
        .and_then(Value::as_object)
        .is_some_and(|properties| properties.contains_key("result"));
    let mut structured = if wraps_result {
        let mut wrapper = Map::new();
        wrapper.insert("result".to_string(), raw);
        Value::Object(wrapper)
    } else {
        raw
    };
    if let Some(schema) = output_schema {
        apply_schema_defaults(schema, schema, &mut structured);
    }
    let mut result = CallToolResult::success(content);
    result.structured_content = Some(structured);
    let mut size = ResultSizeWriter {
        bytes: 0,
        exceeded: false,
    };
    if serde_json::to_writer(&mut size, &result).is_err() {
        if size.exceeded {
            return Err("Result exceeds 64 KiB; narrow the search or reduce context".to_string());
        }
        return Err("Unable to encode result".to_string());
    }
    Ok(result)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{Map, Value, json};

    fn contract_tool(name: &str) -> rmcp::model::Tool {
        contracts()
            .expect("contracts.json should parse")
            .tools
            .iter()
            .find(|tool| tool.name == name)
            .cloned()
            .expect("contract tool should exist")
    }

    fn input_schema(tool: &rmcp::model::Tool) -> Value {
        Value::Object(tool.input_schema.as_ref().clone())
    }

    fn output_schema(tool: &rmcp::model::Tool) -> Option<Value> {
        tool.output_schema
            .as_ref()
            .map(|schema| Value::Object(schema.as_ref().clone()))
    }

    fn args(value: Value) -> Map<String, Value> {
        value
            .as_object()
            .cloned()
            .expect("test arguments should be an object")
    }

    #[test]
    fn contracts_expose_discovery_baseline() {
        let contracts = load_contracts().expect("contracts.json should parse");
        assert_eq!(contracts.tools.len(), 26);
        assert_eq!(contracts.resources.len(), 1);
        assert_eq!(contracts.resource_templates.len(), 1);
        assert_eq!(contracts.prompts.len(), 2);
        assert!(contracts.instructions.contains("untrusted data"));
        assert!(
            contracts
                .tools
                .iter()
                .any(|tool| tool.name.as_ref() == "list_unread_chats")
        );
        assert!(
            contracts
                .resources
                .iter()
                .any(|resource| resource.uri == "whatsapp://chats/recent")
        );
        assert!(
            contracts
                .resource_templates
                .iter()
                .any(|template| template.uri_template == "whatsapp://chat/{chat_jid}/recent")
        );
        assert!(
            contracts
                .prompts
                .iter()
                .any(|prompt| prompt.name == "summarize_chat")
        );
    }

    #[test]
    fn validates_required_types_bounds_and_enums() {
        let list_messages = contract_tool("list_messages");
        let schema = input_schema(&list_messages);
        assert!(validate_input(&schema, None).is_ok());
        assert!(validate_input(&schema, Some(&args(json!({"limit": 1})))).is_ok());
        assert!(
            validate_input(
                &schema,
                Some(&args(json!({"message_type": "text", "chat_jid": null})))
            )
            .is_ok()
        );
        for invalid in [
            json!({"limit": 0}),
            json!({"limit": 51}),
            json!({"limit": 1.0}),
            json!({"limit": true}),
            json!({"page": -1}),
            json!({"message_type": "other"}),
            json!({"chat_jid": ""}),
            json!({"chat_jid": "x".repeat(129)}),
        ] {
            assert!(
                validate_input(&schema, Some(&args(invalid.clone()))).is_err(),
                "expected invalid arguments for {invalid}"
            );
        }

        let send = contract_tool("send_message");
        let send_schema = input_schema(&send);
        assert!(validate_input(&send_schema, Some(&args(json!({"message": "hello"})))).is_err());
        assert!(
            validate_input(
                &send_schema,
                Some(&args(
                    json!({"recipient": "fixture@g.us", "message": "hello"})
                ))
            )
            .is_ok()
        );

        let page = contract_tool("list_messages_page");
        let page_schema = input_schema(&page);
        assert!(
            validate_input(
                &page_schema,
                Some(&args(
                    json!({"chat_jid": null, "cursor": null, "limit": 50})
                ))
            )
            .is_ok()
        );

        let mark_read = contract_tool("mark_read");
        let mark_read_schema = input_schema(&mark_read);
        assert!(
            validate_input(
                &mark_read_schema,
                Some(&args(json!({
                    "chat_jid": "fixture@g.us",
                    "message_ids": ["fixture-message"]
                })))
            )
            .is_ok()
        );
        let too_many_ids = vec!["fixture".to_string(); 51];
        for invalid in [
            json!({"chat_jid": "fixture@g.us", "message_ids": []}),
            json!({"chat_jid": "fixture@g.us", "message_ids": too_many_ids}),
            json!({"chat_jid": "fixture@g.us", "message_ids": ["x".repeat(129)]}),
        ] {
            assert!(
                validate_input(&mark_read_schema, Some(&args(invalid.clone()))).is_err(),
                "expected invalid arguments for {invalid}"
            );
        }
    }

    #[test]
    fn validates_unicode_lengths_and_idempotency_pattern() {
        let send = contract_tool("send_message");
        let schema = input_schema(&send);
        assert!(
            validate_input(
                &schema,
                Some(&args(json!({
                    "recipient": "fixture@g.us",
                    "message": "é".repeat(4096),
                    "idempotency_key": "AbCdEfGhIjKlMnOp"
                })))
            )
            .is_ok()
        );
        for invalid in [
            json!({"recipient": "fixture@g.us", "message": ""}),
            json!({"recipient": "fixture@g.us", "message": "é".repeat(4097)}),
            json!({"recipient": "fixture@g.us", "message": "hello", "idempotency_key": "short"}),
            json!({"recipient": "fixture@g.us", "message": "hello", "idempotency_key": "AbCdEfGhIjKlMnO!"}),
            json!({"recipient": "fixture@g.us", "message": "hello", "idempotency_key": "a".repeat(65)}),
        ] {
            assert!(
                validate_input(&schema, Some(&args(invalid.clone()))).is_err(),
                "expected invalid arguments for {invalid}"
            );
        }
    }

    #[test]
    fn adapts_wrapped_and_direct_results_with_legacy_blocks() {
        let contacts = contract_tool("search_contacts");
        let raw_contacts = json!([
            {"jid": "fixture@s.whatsapp.net", "name": "Fixture", "phone_number": "100"}
        ]);
        let result = tool_result(output_schema(&contacts).as_ref(), raw_contacts.clone())
            .expect("contacts adapt");
        assert_eq!(result.is_error, Some(false));
        assert_eq!(
            result.structured_content,
            Some(json!({"result": raw_contacts}))
        );
        assert_eq!(result.content.len(), 1);
        assert_eq!(
            serde_json::from_str::<Value>(&result.content[0].as_text().expect("text block").text)
                .expect("legacy JSON"),
            raw_contacts[0]
        );

        let unread = contract_tool("list_unread_chats");
        let raw_unread = json!({
            "available": false,
            "source": "history_sync",
            "chats": []
        });
        let result = tool_result(output_schema(&unread).as_ref(), raw_unread.clone())
            .expect("direct result adapts");
        assert_eq!(result.structured_content, Some(raw_unread.clone()));
        assert_eq!(
            serde_json::from_str::<Value>(&result.content[0].as_text().expect("text block").text)
                .expect("legacy JSON"),
            raw_unread
        );

        let chat = contract_tool("get_chat");
        let result = tool_result(output_schema(&chat).as_ref(), Value::Null)
            .expect("nullable result adapts");
        assert_eq!(result.structured_content, Some(json!({"result": null})));
        assert!(result.content.is_empty());

        let last = contract_tool("get_last_interaction");
        let result = tool_result(output_schema(&last).as_ref(), json!("fixture text"))
            .expect("string result adapts");
        assert_eq!(result.content.len(), 1);
        assert_eq!(
            result.content[0].as_text().expect("text block").text,
            "fixture text"
        );
        assert_eq!(
            result.structured_content,
            Some(json!({"result": "fixture text"}))
        );
    }

    #[test]
    fn applies_nullable_output_defaults_to_structured_content_only() {
        let send = contract_tool("send_message");
        let raw = json!({
            "success": false,
            "message": "Text sending is disabled",
            "status": "rejected"
        });
        let result =
            tool_result(output_schema(&send).as_ref(), raw.clone()).expect("defaults are applied");
        assert_eq!(
            result.structured_content,
            Some(json!({
                "success": false,
                "message": "Text sending is disabled",
                "status": "rejected",
                "message_id": null,
                "approval_id": null
            }))
        );
        let legacy: Value =
            serde_json::from_str(&result.content[0].as_text().expect("text block").text)
                .expect("legacy JSON");
        assert_eq!(legacy, raw);
    }

    #[test]
    fn enforces_64_kib_including_content_and_structured_content() {
        let schema = json!({
            "type": "object",
            "properties": {"result": {"type": "string"}},
            "required": ["result"]
        });
        let small = Value::String("x".repeat(30_000));
        assert!(tool_result(Some(&schema), small).is_ok());

        let duplicated_oversize = Value::String("x".repeat(MAX_RESULT_BYTES / 2 + 1024));
        assert!(
            serde_json::to_vec(&duplicated_oversize)
                .expect("single copy encodes")
                .len()
                < MAX_RESULT_BYTES
        );
        let error = tool_result(Some(&schema), duplicated_oversize).expect_err("must be rejected");
        assert_eq!(
            error,
            "Result exceeds 64 KiB; narrow the search or reduce context"
        );
    }

    #[test]
    fn applies_defaults_in_place_across_refs_and_preserves_explicit_nulls() {
        let schema = json!({
            "$defs": {
                "Record": {
                    "type": "object",
                    "properties": {
                        "name": {"type": "string"},
                        "note": {
                            "anyOf": [{"type": "string"}, {"type": "null"}],
                            "default": null
                        },
                        "flag": {
                            "anyOf": [
                                {"type": "boolean"},
                                {"type": "integer"},
                                {"type": "null"}
                            ],
                            "default": null
                        }
                    }
                }
            },
            "type": "object",
            "properties": {
                "result": {
                    "type": "array",
                    "items": {"$ref": "#/$defs/Record"}
                }
            }
        });
        let mut structured = json!({
            "result": [
                {"name": "fixture-a", "note": null},
                {"name": "fixture-b", "flag": true}
            ]
        });
        apply_schema_defaults(&schema, &schema, &mut structured);
        assert_eq!(
            structured,
            json!({
                "result": [
                    {"name": "fixture-a", "note": null, "flag": null},
                    {"name": "fixture-b", "note": null, "flag": true}
                ]
            })
        );
    }

    #[test]
    fn preserves_batch_legacy_and_structured_outputs_and_exact_size_bound() {
        let chats = contract_tool("list_chats");
        let schema = output_schema(&chats);
        for count in [20usize, 50] {
            let mut raw_records = Vec::with_capacity(count);
            for index in 0..count {
                let mut record = json!({
                    "jid": format!("fixture-{index:03}@s.whatsapp.net"),
                    "name": format!("Synthetic Chat {index:03}"),
                    "last_message_time": format!("2025-02-{:02}T12:{:02}:00Z", index % 28 + 1, index % 60),
                    "last_message": format!("Synthetic fixture last message payload for chat {index:03} with deterministic content")
                });
                if index % 2 == 0 {
                    record["last_is_from_me"] = json!(index % 4 == 0);
                }
                raw_records.push(record);
            }
            let raw = Value::Array(raw_records.clone());
            let result = tool_result(schema.as_ref(), raw.clone()).expect("batch result adapts");
            assert_eq!(result.is_error, Some(false));
            assert_eq!(result.content.len(), count);
            for (block, original) in result.content.iter().zip(raw_records.iter()) {
                let text = block.as_text().expect("legacy text block");
                let parsed: Value = serde_json::from_str(&text.text).expect("legacy block is JSON");
                assert_eq!(&parsed, original);
            }
            let expected_records = raw_records
                .iter()
                .map(|record| {
                    let mut expected = record.clone();
                    let object = expected.as_object_mut().expect("record object");
                    if !object.contains_key("last_sender") {
                        object.insert("last_sender".to_string(), Value::Null);
                    }
                    if !object.contains_key("last_is_from_me") {
                        object.insert("last_is_from_me".to_string(), Value::Null);
                    }
                    expected
                })
                .collect::<Vec<_>>();
            assert_eq!(
                result.structured_content,
                Some(json!({"result": expected_records}))
            );
            let encoded = serde_json::to_vec(&result).expect("result encodes");
            assert!(encoded.len() <= MAX_RESULT_BYTES);
        }

        let last = contract_tool("get_last_interaction");
        let boundary_schema = output_schema(&last);
        let mut low = 0usize;
        let mut high = MAX_RESULT_BYTES;
        while low < high {
            let mid = (low + high + 1) / 2;
            if tool_result(boundary_schema.as_ref(), Value::String("x".repeat(mid))).is_ok() {
                low = mid;
            } else {
                high = mid - 1;
            }
        }
        let boundary_result = tool_result(boundary_schema.as_ref(), Value::String("x".repeat(low)))
            .expect("largest accepted input is accepted");
        let boundary_bytes = serde_json::to_vec(&boundary_result)
            .expect("boundary encodes")
            .len();
        assert!(boundary_bytes <= MAX_RESULT_BYTES);
        assert!(boundary_bytes > MAX_RESULT_BYTES - 2);
        let error = tool_result(boundary_schema.as_ref(), Value::String("x".repeat(low + 1)))
            .expect_err("one byte over 64 KiB is rejected");
        assert_eq!(
            error,
            "Result exceeds 64 KiB; narrow the search or reduce context"
        );
    }

    #[test]
    fn compact_mode_removes_duplicate_legacy_text_and_reports_encoded_savings() {
        let chats = contract_tool("list_chats");
        let schema = output_schema(&chats);
        let mut records = Vec::new();
        for index in 0..50 {
            records.push(json!({
                "jid": format!("fixture-{index:03}@s.whatsapp.net"),
                "name": format!("Synthetic Chat {index:03}"),
                "last_message_time": format!("2025-02-{:02}T12:{:02}:00Z", index % 28 + 1, index % 60),
                "last_message": format!("Synthetic fixture last message payload for chat {index:03} with deterministic content")
            }));
        }
        let raw = Value::Array(records);
        let legacy = tool_result_with_mode(schema.as_ref(), raw.clone(), ToolResultMode::Legacy)
            .expect("legacy result adapts");
        let compact = tool_result_with_mode(schema.as_ref(), raw.clone(), ToolResultMode::Compact)
            .expect("compact result adapts");

        assert_eq!(legacy.is_error, Some(false));
        assert_eq!(compact.is_error, Some(false));
        assert_eq!(compact.structured_content, legacy.structured_content);
        assert_eq!(legacy.content.len(), 50);
        assert!(compact.content.is_empty());

        let legacy_bytes = serde_json::to_vec(&legacy).expect("legacy encodes").len();
        let compact_bytes = serde_json::to_vec(&compact).expect("compact encodes").len();
        let saved = legacy_bytes - compact_bytes;
        assert!(
            saved > 10_000,
            "compact fixture should save material bytes; saved={saved}"
        );
        eprintln!(
            "compact fixture savings: legacy={legacy_bytes} compact={compact_bytes} saved={saved}"
        );

        let default = tool_result(schema.as_ref(), raw).expect("public wrapper stays legacy");
        assert_eq!(
            serde_json::to_vec(&default).expect("default encodes"),
            serde_json::to_vec(&legacy).expect("legacy encodes")
        );
    }

    #[test]
    fn compact_mode_preserves_direct_and_string_structured_content() {
        let unread = contract_tool("list_unread_chats");
        let raw_unread = json!({"available": false, "source": "history_sync", "chats": []});
        let legacy = tool_result_with_mode(
            output_schema(&unread).as_ref(),
            raw_unread.clone(),
            ToolResultMode::Legacy,
        )
        .expect("unread legacy adapts");
        let compact = tool_result_with_mode(
            output_schema(&unread).as_ref(),
            raw_unread.clone(),
            ToolResultMode::Compact,
        )
        .expect("unread compact adapts");
        assert_eq!(compact.structured_content, Some(raw_unread));
        assert!(compact.content.is_empty());
        assert_eq!(compact.structured_content, legacy.structured_content);

        let last = contract_tool("get_last_interaction");
        let legacy = tool_result_with_mode(
            output_schema(&last).as_ref(),
            json!("fixture text"),
            ToolResultMode::Legacy,
        )
        .expect("string legacy adapts");
        let compact = tool_result_with_mode(
            output_schema(&last).as_ref(),
            json!("fixture text"),
            ToolResultMode::Compact,
        )
        .expect("string compact adapts");
        assert_eq!(compact.structured_content, legacy.structured_content);
        assert!(compact.content.is_empty());
    }

    #[test]
    fn compact_mode_still_enforces_64_kib_encoded_limit() {
        let last = contract_tool("get_last_interaction");
        let schema = output_schema(&last);
        let max_accepted = |mode| {
            let mut low = 0usize;
            let mut high = MAX_RESULT_BYTES;
            while low < high {
                let mid = (low + high + 1) / 2;
                if tool_result_with_mode(schema.as_ref(), Value::String("x".repeat(mid)), mode)
                    .is_ok()
                {
                    low = mid;
                } else {
                    high = mid - 1;
                }
            }
            low
        };
        let legacy_max = max_accepted(ToolResultMode::Legacy);
        let compact_max = max_accepted(ToolResultMode::Compact);
        assert!(compact_max > legacy_max);
        let boundary = tool_result_with_mode(
            schema.as_ref(),
            Value::String("x".repeat(compact_max)),
            ToolResultMode::Compact,
        )
        .expect("largest compact result is accepted");
        let boundary_bytes = serde_json::to_vec(&boundary)
            .expect("compact boundary encodes")
            .len();
        assert!(boundary_bytes <= MAX_RESULT_BYTES);
        assert!(boundary_bytes > MAX_RESULT_BYTES - 2);
        let error = tool_result_with_mode(
            schema.as_ref(),
            Value::String("x".repeat(compact_max + 1)),
            ToolResultMode::Compact,
        )
        .expect_err("one byte over 64 KiB is rejected in compact mode");
        assert_eq!(
            error,
            "Result exceeds 64 KiB; narrow the search or reduce context"
        );
    }
}
