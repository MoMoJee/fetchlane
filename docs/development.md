# 开发与验证

> 最近核对 2026-12-12 · 正在实施首版

首版使用 Go 1.27.5、SQLite、React 19、TypeScript、Vite 8 和 Node.js 24 LTS。工具、目录、锁定方式、构建及首个工程任务见 [工程基线](plan/first-release/engineering-baseline.md)。F01 已交付同源工程、依赖锁文件与 CI 定义。后续按执行清单推进。当前验证范围是 Markdown 链接与索引、默认配置 JSON、许可证、公开内容和 Git 状态。应用启动后须校验配置契约，确认 [默认值](../config/defaults.json) 与受控部署覆盖。

1. 检查工作区和现有文档，在 [计划目录](plan/index.md) 先写目标、范围、步骤与验收。
2. 实施并执行与改动相称的验证。更新受影响的专题文档和索引，把阶段结果写回计划并追加 [变更说明](changelog/index.md)。
3. 只暂存本任务文件，检查暂存差异及公开发布边界。主分支为 `main`，独立开发分支用 `codex/<slug>`。
4. 提交标题用 `<type>(<scope>): <subject>`，正文末尾列 `Plan:` 和 `Changelog:` 的仓库相对路径。报告实际验证和待办。同步 GitLab `origin/main` 和 GitHub `github/main`，核对本地 `main` 与两端提交哈希一致。拉取和推送均保留已发布历史。GitHub 发布前审查将推送的全部新增提交，确保只包含可公开的应用资料。遇到分叉先核对差异，禁止强推覆盖。
