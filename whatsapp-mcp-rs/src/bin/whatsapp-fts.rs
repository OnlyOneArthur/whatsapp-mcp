//! Standalone opt-in management command for the derived local FTS5 index.

use std::ffi::OsString;
use std::process::ExitCode;
use whatsapp_mcp_server::fts::{configured_path, purge_fts_index, sync_fts_index};

const FTS_DB_ENV: &str = "WHATSAPP_MCP_FTS_DB_PATH";

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Command {
    Sync,
    Purge,
    Help,
}

fn parse_args<I>(args: I) -> Result<Command, ()>
where
    I: IntoIterator<Item = OsString>,
{
    let mut values: Vec<OsString> = args.into_iter().collect();
    if values.is_empty() {
        return Ok(Command::Help);
    }
    if values.len() != 1 {
        return Err(());
    }
    match values.pop().as_deref().and_then(|value| value.to_str()) {
        Some("sync") | Some("--sync") => Ok(Command::Sync),
        Some("--purge") => Ok(Command::Purge),
        Some("--help") | Some("-h") => Ok(Command::Help),
        _ => Err(()),
    }
}

fn print_help() {
    println!(
        "Manage the opt-in local FTS5 index\n\n\
         Usage: whatsapp-fts sync | --sync\n\
                whatsapp-fts --purge\n\
         \n\
         Options:\n\
           --sync     reconcile the derived index with the read-only source store\n\
           --purge    remove only WHATSAPP_MCP_FTS_DB_PATH and its SQLite sidecars\n\
           -h, --help show this help"
    );
}

fn configured_or_print() -> Result<Option<std::path::PathBuf>, ExitCode> {
    match configured_path() {
        Ok(Some(path)) => Ok(Some(path)),
        Ok(None) => {
            eprintln!("{FTS_DB_ENV} is not set");
            Err(ExitCode::from(2))
        }
        Err(error) => {
            eprintln!("fts_index: {error}");
            Err(ExitCode::from(1))
        }
    }
}

fn main() -> ExitCode {
    let command = match parse_args(std::env::args_os().skip(1)) {
        Ok(command) => command,
        Err(()) => {
            eprintln!("whatsapp-fts: invalid arguments");
            print_help();
            return ExitCode::from(2);
        }
    };

    match command {
        Command::Help => {
            print_help();
            ExitCode::SUCCESS
        }
        Command::Sync => {
            let configured = match configured_or_print() {
                Ok(path) => path,
                Err(code) => return code,
            };
            if configured.is_none() {
                return ExitCode::from(2);
            }
            match sync_fts_index() {
                Ok(_) => {
                    println!("FTS index synced");
                    ExitCode::SUCCESS
                }
                Err(error) => {
                    eprintln!("fts_index: {error}");
                    ExitCode::from(1)
                }
            }
        }
        Command::Purge => {
            let path = match configured_or_print() {
                Ok(path) => path,
                Err(code) => return code,
            };
            let Some(path) = path else {
                return ExitCode::from(2);
            };
            match purge_fts_index(&path) {
                Ok(()) => {
                    println!("FTS index purged");
                    ExitCode::SUCCESS
                }
                Err(error) => {
                    eprintln!("fts_index: {error}");
                    ExitCode::from(1)
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(values: &[&str]) -> Vec<OsString> {
        values.iter().map(OsString::from).collect()
    }

    #[test]
    fn parses_explicit_commands() {
        assert_eq!(parse_args(args(&[])), Ok(Command::Help));
        assert_eq!(parse_args(args(&["sync"])), Ok(Command::Sync));
        assert_eq!(parse_args(args(&["--sync"])), Ok(Command::Sync));
        assert_eq!(parse_args(args(&["--purge"])), Ok(Command::Purge));
        assert_eq!(parse_args(args(&["--help"])), Ok(Command::Help));
        assert_eq!(parse_args(args(&["unknown"])), Err(()));
        assert_eq!(parse_args(args(&["--sync", "--purge"])), Err(()));
    }
}
