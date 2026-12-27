use serde_json::json;
use std::time::Instant;
use whatsapp_mcp_server::reads;

fn peak_rss_kib() -> Option<u64> {
    let status = std::fs::read_to_string("/proc/self/status").ok()?;
    status.lines().find_map(|line| {
        line.strip_prefix("VmHWM:")
            .and_then(|rest| rest.split_whitespace().next())
            .and_then(|value| value.parse::<u64>().ok())
    })
}

fn main() {
    let repeat = std::env::args()
        .nth(1)
        .and_then(|value| value.parse::<usize>().ok())
        .filter(|value| *value > 0)
        .unwrap_or(1);
    let args = json!({"limit": 20, "include_context": false});
    let mut timings_ms = Vec::with_capacity(repeat);
    let mut result_chars = 0usize;
    for _ in 0..repeat {
        let started = Instant::now();
        let value = match reads::call("list_messages", &args) {
            Ok(value) => value,
            Err(error) => {
                eprintln!("bench_read: {error}");
                std::process::exit(2);
            }
        };
        timings_ms.push(started.elapsed().as_secs_f64() * 1000.0);
        result_chars = value
            .as_str()
            .map(|text| text.len())
            .unwrap_or_else(|| value.to_string().len());
    }
    let mut sorted = timings_ms.clone();
    sorted.sort_by(|a, b| a.partial_cmp(b).unwrap_or(std::cmp::Ordering::Equal));
    let min_ms = sorted[0];
    let max_ms = sorted[sorted.len() - 1];
    let median_ms = if sorted.len() % 2 == 0 {
        (sorted[sorted.len() / 2 - 1] + sorted[sorted.len() / 2]) / 2.0
    } else {
        sorted[sorted.len() / 2]
    };
    println!(
        "{}",
        json!({
            "tool": "list_messages",
            "limit": 20,
            "include_context": false,
            "repeat": repeat,
            "min_ms": (min_ms * 1000.0).round() / 1000.0,
            "median_ms": (median_ms * 1000.0).round() / 1000.0,
            "max_ms": (max_ms * 1000.0).round() / 1000.0,
            "result_chars": result_chars,
            "peak_rss_kib": peak_rss_kib(),
        })
    );
}
