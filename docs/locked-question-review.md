# 低档主会话遇到新的分析问题

先查出一个已有字段，再追问“增加这次校验会让请求多等多久”，是两次不同的提问。即使新提问有独立的问题 ID，Claude Code 也可能把上一轮 Flash 的签名 thinking 历史一起发来。普通路由为保持这段历史的兼容性，会跳过模型分类并沿用原模型。

在 `mode: "auto"`、`classifier.enabled: true` 的协作会话中（例如 `router claude --cooperate`），当历史来源已知为低档、且历史保护阻止原有分类时，Router 对新的人类提问使用现有低档分类器评估一次。分类输入为限长问题、近期普通文本和工具错误计数。重试、工具续跑和通过工具 ID 确认属于原问题的后台通知共享这次评估。普通会话、固定档位及未知来源沿用各自的历史策略。

如果分类器明确建议高级判断并达到已有置信门槛，主会话可以继续使用 Flash 收集证据。Router 在首次能归到该问题的 Read、Grep、Glob、Bash 或 MCP 调用前，通过 Claude Code 的 PreToolUse 提醒主会话将问题、证据和验收条件交给前台 `router-reviewer`。高级 reviewer 使用独立上下文。若主会话直接收尾，Stop 钩子有准确的问题 ID、当前低档请求可委派且尚无 reviewer 活动时，可以请求再继续一次。两种提醒各限一次。是否执行委派取决于客户端、工具权限和主会话；用户允许的范围仍适用。

reviewer 返回本身不会强制切换带低档签名的主会话。执行子代理启动、旧回执或无归属的工具结果也保留历史保护。只有本轮成功的 Agent/Task 工具结果与已结束的 executor 回执精确对应时，才按剩余工作恢复普通统筹决策。后续命中既有的明确复杂度或内容能力规则时，Router 仍按对应的升级和兼容性策略派发。缓存估计及 Jev 旁路对照沿用原流程。要关闭新题复核，可在现有 `cooperation` 对象设置 `"disable_locked_question_review": true`。

到「我的问题 → 协作详情」查看新题分类、提示及 reviewer 状态。「查看请求」能分别查到付费分类、主会话实际档位和独立 reviewer 的模型请求。分类建议高级、钩子已提示和高级请求已派发是三个可分别核对的事件。

本地验证可运行 `go test -race ./...`。编译 `bin/router` 后运行 `python3 scripts/validate_cooperation.py`，其中 `locked-review` 和 `locked-stop` 使用真实 Claude Code、同一会话的两次输入及本机模拟模型，分别验证工具前和收尾时的提示与实际 reviewer 请求。
