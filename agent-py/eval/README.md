# M4.1 离线评测流水线

对比两种方案在真实历史 Bug 修复 Commit 数据集上的表现：

- **Baseline**：单次把 Diff 裸塞给 LLM（无工具、无 Critic、无脱敏流程），要求返回结构化 findings。
- **Full Agent**：复用 `app.graph.build_review_graph`，启用本地脱敏、跨文件 MCP 工具探索、Draft + Critic 反思降噪与过滤。

## 目录结构

```
eval/
├── build_dataset.py       # 从真实开源仓库历史修复 Commit 构建样本
├── metrics.py             # 行号匹配、Recall / Precision、耗时与成本汇总
├── runner.py              # 评测核心与 Markdown/JSON 报告生成
├── run_eval.py            # CLI 入口
├── dataset/
│   ├── samples.jsonl      # 49 条真实历史 Bug 修复样本
│   └── README.md          # 数据集构造说明
└── results/               # 运行产物（已 gitignore，仅保留 .gitkeep）
```

## 运行评测

需要可用的 OpenAI 兼容 LLM 配置：

```bash
cd agent-py
export LLM_API_KEY="你的 Key"
export LLM_BASE_URL="https://api.deepseek.com/v1"
export LLM_MODEL="deepseek-chat"

# 先小样本冒烟
.venv/bin/python eval/run_eval.py --limit 3 --tag smoke

# 全量 49 条（Baseline + Full Agent）
.venv/bin/python eval/run_eval.py --tag full

# 只跑 Baseline 或只跑 Full
.venv/bin/python eval/run_eval.py --mode baseline --tag baseline
.venv/bin/python eval/run_eval.py --mode full --tag full
```

常用参数：

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `--dataset` | `eval/dataset/samples.jsonl` | 数据集路径 |
| `--output-dir` | `eval/results` | 报告输出目录（生成 `eval-<时间>-<tag>.json/.md`） |
| `--cache-dir` | `eval/.cache/repos` | 仓库缓存目录；不存在时自动 `git clone` |
| `--mode` | `both` | `both` / `baseline` / `full` |
| `--limit` | `0` | 仅评测前 N 条（0 表示全量） |
| `--model` | 环境变量 `LLM_MODEL` | 评测模型 |
| `--line-tolerance` | `3` | 行号匹配容差（±N 行） |
| `--max-tool-rounds` | `4` | Full Agent 跨文件工具最大轮数 |
| `--input-price-per-million` | `2.0` | 输入成本估算（元 / 百万 tokens） |
| `--output-price-per-million` | `8.0` | 输出成本估算（元 / 百万 tokens） |

## 指标定义

- **Recall（检出率）**：至少有一条预测命中 Ground Truth（同文件且行号在 ±容差内）的样本数 / 总样本数。
- **Precision（有效率）**：命中 Ground Truth 的预测数 / 全部预测数（微平均）。
- **平均耗时**：每条样本端到端平均耗时（秒），包含 LLM 调用与工具/图执行。
- **平均成本**：按 Token 用量与输入/输出单价折算的单次平均人民币成本。
- **错误数**：LLM 调用或工作区检出失败被记为错误的样本数（错误样本按未命中计入 Recall）。

## 单元测试

```bash
cd agent-py
.venv/bin/python -m unittest tests.test_eval -v
```

测试覆盖指标匹配与容差、数据集完整性（49 条样本字段/行号/Commit）、Fake LLM 下 Baseline 与 Full Agent 端到端评测、Markdown/JSON 报告生成、异常记录。
