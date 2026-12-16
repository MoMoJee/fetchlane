# 开发与验证

> 最近核对 2026-12-16 · 当前开发流程

项目使用 Go 1.27.5、SQLite、React 19、TypeScript、Vite 8、Node.js 24.24.0 和 npm 11.21.3。工具、目录、锁定方式、构建及启动见 [工程基线](plan/first-release/engineering-baseline.md)。代码推送只同步仓库。开发和发布人员按[测试运行手册](plan/first-release/verification.md)执行所需测试并手动构建发布产物。应用启动后须校验配置契约，确认 [默认值](../config/defaults.json) 与受控部署覆盖。

## 本地构建与预览

在仓库根目录先构建网页，Go 会嵌入构建产物。

```sh
npm --prefix web ci
npm --prefix web run build
go run ./cmd/fetchlane serve --listen 127.0.0.1:8080
```

打开[登录页](http://127.0.0.1:8080/login)，通过 `/healthz` 和 `/api/v1/version` 检查进程和构建信息。预览模式提供页面和基础探测。验证登录和下载时，按[初始化顺序](operations/runtime-contract.md#初始化顺序)配置数据库、存储卷和下载器，应用迁移并创建管理员，再带 `--config` 启动。

## 协作与发布

项目协调者负责校验和发布仓库，同步私有 GitLab 项目与[公开 GitHub 仓库](https://github.com/MoMoJee/fetchlane)。部署人员按[部署说明](operations/deployment.md#私有运维登记)查找私有运维登记。

1. 检查工作区和现有文档，在 [计划目录](plan/index.md) 先写目标、范围、步骤与验收。
2. 实施并执行与改动相称的验证。更新受影响的专题文档和索引，把阶段结果写回计划并追加 [变更说明](changelog/index.md)。
3. 只暂存本任务文件，检查暂存差异及公开发布边界。主分支为 `main`，独立开发分支用 `codex/<slug>`。
4. 提交标题用 `<type>(<scope>): <subject>`，正文末尾列 `Plan:` 和 `Changelog:` 的仓库相对路径。报告实际验证和待办。同步 GitLab `origin/main` 和 GitHub `github/main`，核对本地 `main` 与两端提交哈希一致。拉取和推送均保留已发布历史。GitHub 发布前审查将推送的全部新增提交，确保只包含可公开的应用资料。遇到分叉先核对差异，禁止强推覆盖。
