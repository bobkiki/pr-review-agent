"""M2.4 MCP 代码上下文探索服务（stdio）。

启动时通过环境变量 `PR_REVIEW_WORKSPACE` 指定只读工作区根目录。
"""

from __future__ import annotations

import os
from pathlib import Path

from mcp.server.mcpserver import MCPServer

from app import code_tools

mcp = MCPServer("pr-review-code-tools")


def _workspace_root() -> Path:
    root = os.environ.get("PR_REVIEW_WORKSPACE", "")
    if not root:
        raise RuntimeError("未设置 PR_REVIEW_WORKSPACE 环境变量")
    p = Path(root).resolve()
    if not p.is_dir():
        raise RuntimeError(f"工作区目录不存在：{p}")
    return p


@mcp.tool()
def read_file_range(path: str, start_line: int = 1, end_line: int | None = None) -> str:
    """读取工作区内指定文件的指定行区间（单次最多 200 行）。"""
    try:
        return code_tools.to_json(
            code_tools.read_file_range(_workspace_root(), path, start_line=start_line, end_line=end_line)
        )
    except Exception as exc:
        return code_tools.to_json({"error": str(exc)})


@mcp.tool()
def search_symbol_references(symbol: str, max_results: int = 50) -> str:
    """用 ripgrep 检索函数/类型/符号在全仓库的跨文件引用位置。"""
    try:
        return code_tools.to_json(
            code_tools.search_symbol_references(_workspace_root(), symbol, max_results=max_results)
        )
    except Exception as exc:
        return code_tools.to_json({"error": str(exc)})


@mcp.tool()
def get_symbol_definition(symbol: str, path: str | None = None) -> str:
    """基于 tree-sitter 提取 Go/Python 函数、方法、结构体/类的完整定义代码块。"""
    try:
        return code_tools.to_json(
            code_tools.get_symbol_definition(_workspace_root(), symbol, path=path)
        )
    except Exception as exc:
        return code_tools.to_json({"error": str(exc)})


@mcp.tool()
def get_git_history(
    path: str | None = None,
    start_line: int | None = None,
    end_line: int | None = None,
    max_commits: int = 5,
) -> str:
    """查看目标文件或代码块近期提交说明，辅助理解历史修改意图。"""
    try:
        return code_tools.to_json(
            code_tools.get_git_history(
                _workspace_root(),
                path=path,
                start_line=start_line,
                end_line=end_line,
                max_commits=max_commits,
            )
        )
    except Exception as exc:
        return code_tools.to_json({"error": str(exc)})


if __name__ == "__main__":
    mcp.run(transport="stdio")
