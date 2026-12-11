import asyncio
import sys
from pathlib import Path

from mcp import ClientSession, StdioServerParameters
from mcp.client.stdio import stdio_client


async def main() -> None:
    server = StdioServerParameters(
        command=sys.executable, args=[str(Path(__file__).with_name("main.py"))]
    )
    async with (
        asyncio.timeout(20),
        stdio_client(server) as (read, write),
        ClientSession(read, write) as session,
    ):
        await session.initialize()
        tools = (await session.list_tools()).tools
        missing = {"search_contacts", "list_messages"} - {tool.name for tool in tools}
        if missing:
            raise AssertionError(f"Missing MCP tools: {', '.join(sorted(missing))}")
        print(f"MCP initialized; {len(tools)} tools listed")


if __name__ == "__main__":
    asyncio.run(main())
