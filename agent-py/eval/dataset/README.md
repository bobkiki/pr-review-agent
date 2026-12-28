# 离线评测数据集（M4.1）

本目录存放从公开开源仓库真实历史 Bug 修复 Commit 构建的评测样本，供 `eval/run_eval.py` 做 Baseline 与 Full Agent 对比实验。

## 数据规模

| 仓库 | 样本数 |
| --- | ---: |
| `pallets/click` | 16 |
| `psf/requests` | 11 |
| `pallets/werkzeug` | 10 |
| `pallets/itsdangerous` | 8 |
| `pallets/markupsafe` | 4 |
| **合计** | **49** |

- 提交时间跨度：2012-08 ~ 2026-12
- 平均 Diff 长度：约 1,510 字符
- 平均 Ground Truth 行数：约 5.6 行

## 样本构造方法

对每个真实 Bug 修复 Commit `F`（父提交 `P`）：

1. **输入 Diff**：使用 `git diff F P`（即修复 Commit 的反向 Diff），模拟一个「会引入该 Bug 的 PR Diff」。因此评测任务是让审查 Agent 在包含该 Bug 的变更中定位问题，而不是审查已经修好的代码。
2. **仓库快照**：`base_commit = P`，评测时通过 `git worktree` 检出 `P` 的完整仓库快照供跨文件工具读取。
3. **Ground Truth**：
   - `bug_files`：修复 Commit 修改的源码文件（排除测试、文档、示例、纯 lint/typo/注释类提交）
   - `bug_lines`：反向 Diff 中新增行在 `P` 中的右侧行号（即修复前含 Bug 的代码行）
   - `root_cause`：真实修复 Commit Message（含根因说明，截断至 1200 字符）
4. **脱敏**：生成的 Diff 经过 `app.secret_redactor.redact_diff` 处理，避免把疑似密钥写入数据集（行号保持不变）。

## 样本字段

```json
{
  "id": "pallets-click-7e2545f4",
  "repo": "pallets/click",
  "repo_url": "https://github.com/pallets/click.git",
  "fix_commit": "<40 位 SHA>",
  "base_commit": "<40 位父提交 SHA>",
  "fix_date": "2025-...",
  "fix_summary": "Fix name clash after normalization ...",
  "root_cause": "完整 Commit Message",
  "diff_text": "反向 Unified Diff（会引入 Bug 的 PR）",
  "bug_files": ["src/click/core.py"],
  "bug_lines": {"src/click/core.py": [1407, 1410, 1413, 1414]},
  "changed_files": ["src/click/core.py"]
}
```

## 重建数据集

```bash
cd agent-py
.venv/bin/python eval/build_dataset.py \
  --cache-dir eval/.cache/repos \
  --output eval/dataset/samples.jsonl
```

> 说明：数据集为真实开源 Commit 的**反向 Diff** 构造，Ground Truth 以修复 Commit 的改动行与 Commit Message 为依据，属于自动化构造的近似标注；行号匹配使用 ±3 行容差以降低 LLM 行号漂移噪声。
