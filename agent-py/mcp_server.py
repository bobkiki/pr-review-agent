"""M2.4 MCP 代码上下文探索服务（支持 stdio 独立进程与进程内隔离调用双形态）。

- 独立进程模式（stdio）：启动时通过环境变量 `PR_REVIEW_WORKSPACE` 指定只读工作区根目录；
- 进程内模式（LangGraph 节点调用）：通过 `build_mcp_server(workspace_root)` 绑定单任务隔离目录，并发安全。
"""

from __future__ import annotations

import asyncio
import os
from pathlib import Path

from mcp.server.mcpserver import MCPServer

from app import code_tools


def build_mcp_server(workspace_root: Path | str | None = None) -> MCPServer:
    server = MCPServer("pr-review-code-tools")

    def _resolve_root() -> Path:
        if workspace_root is not None:
            p = Path(workspace_root).resolve()
        else:
            root = os.environ.get("PR_REVIEW_WORKSPACE", "")
            if not root:
                raise RuntimeError("未设置 PR_REVIEW_WORKSPACE 环境变量")
            p = Path(root).resolve()
        if not p.is_dir():
            raise RuntimeError(f"工作区目录不存在：{p}")
        return p

    @server.tool()
    async def read_file_range(path: str, start_line: int = 1, end_line: int | None = None) -> str:
        """读取工作区内指定文件的指定行区间（单次最多 200 行，自动 DLP 脱敏）。"""
        try:
            data = await asyncio.to_thread(
                code_tools.read_file_range,
                _resolve_root(),
                path,
                start_line=start_line,
                end_line=end_line,
            )
            return code_tools.to_json(data)
        except Exception as exc:  # noqa: BLE001
            return code_tools.to_json({"error": str(exc)})

    @server.tool()
    async def search_symbol_references(symbol: str, max_results: int = 50) -> str:
        """用 ripgrep 检索函数/类型/符号在全仓库的跨文件引用位置（自动 DLP 脱敏）。"""
        try:
            data = await asyncio.to_thread(
                code_tools.search_symbol_references,
                _resolve_root(),
                symbol,
                max_results=max_results,
            )
            return code_tools.to_json(data)
        except Exception as exc:  # noqa: BLE001
            return code_tools.to_json({"error": str(exc)})

    @server.tool()
    async def get_symbol_definition(symbol: str, path: str | None = None) -> str:
        """基于 tree-sitter 提取 Go/Python 函数、方法、结构体/类的完整定义代码块（自动 DLP 脱敏）。"""
        try:
            data = await asyncio.to_thread(
                code_tools.get_symbol_definition,
                _resolve_root(),
                symbol,
                path=path,
            )
            return code_tools.to_json(data)
        except Exception as exc:  # noqa: BLE001
            return code_tools.to_json({"error": str(exc)})

    @server.tool()
    async def get_git_history(
        path: str | None = None,
        start_line: int | None = None,
        end_line: int | None = None,
        max_commits: int = 5,
    ) -> str:
        """查看目标文件或代码块近期提交说明，辅助理解历史修改意图（自动 DLP 脱敏）。"""
        try:
            data = await asyncio.to_thread(
                code_tools.get_git_history,
                _resolve_root(),
                path=path,
                start_line=start_line,
                end_line=end_line,
                max_commits=max_commits,
            )
            return code_tools.to_json(data)
        except Exception as exc:  # noqa: BLE001
            return code_tools.to_json({"error": str(exc)})

    return server


mcp = build_mcp_server()


if __name__ == "__main__":
    mcp.run(transport="stdio")
