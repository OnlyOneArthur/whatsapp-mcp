# WhatsApp MCP server

Unofficial, local stdio server. It requires a separately configured WhatsApp
bridge for message ingestion. It is read-only by default; media stays disabled.

Build and install locally with the lockfile from the full checkout. Launch with
`python -I -m whatsapp_mcp_server.main` and set `WHATSAPP_MCP_DATA_DIR` to the
absolute directory containing `messages.db`. The server never opens the linked
device session database. No package has been published.
