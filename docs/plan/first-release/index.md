# FetchLane 首版执行手册

> 最近核对 2026-12-14 · 首版任务 `2026-12-12-02-first-release-delivery`

本手册保留首版任务编号和验收方法。当前部署请查[运行配置](../../operations/runtime-contract.md)和[最新发布依据](../../index.md)。早期候选中的版本号、迁移数和百度禁派发例外只适用于相应批次。

| 入口 | 可直接用于 |
|---|---|
| [工程基线](engineering-baseline.md) | 选型、版本和依赖锁定、目录、配置和构建命令 |
| [实施任务清单](implementation.md) | F01–F20 的依赖、负责人角色、步骤、文件落点、交付物、通过条件与外部联调分支 |
| [数据与 API 契约](backend-contracts.md) | SQLite 迁移、接口、错误、状态、调度事务、文件移交及恢复顺序 |
| [React 前端方案](web.md) | 路由、页面、交互、权限、异常状态及浏览器验收 |
| [测试运行手册](verification.md) | 可复跑命令、测试夹具、E01–E18、发布与回滚检查及结果模板 |
| [候选验收清单](candidate-acceptance.md) | 按候选版本追踪实机证据、自动化与发布待办 |
| [首版总计划](../2026-12-12-02-first-release-delivery.md) | 阶段、风险、状态、业务与运维分工与已确认输入 |

## 从哪里开始

1. 本地开发按[工程基线](engineering-baseline.md)安装依赖并先构建网页。代码变更按[开发规范](../../development.md)提交与同步。
2. 变更请求或响应时核对 [OpenAPI](../../../api/openapi.yaml)、Go 路由和前端类型。新增迁移时验证空库、旧库升级和离线恢复。
3. 按影响范围运行 E 用例。另查[智能 HTTP 竞速](../../operations/smart-http-racing.md)、[节点操作](../../operations/surge-node-acceptance.md)与[索引成品恢复](../../operations/runtime-contract.md#恢复与验收命令)的专项步骤。

## 执行记录格式

每项 F 领取时登记负责人角色、前置状态、目标提交和当期测试。每次接手先从上一条已通过 E 用例的证据复跑，再继续下一步。阻塞可以细到任务的一条联调分支，登记受阻命令、原因、解除输入和独立可继续的工作。

```text
任务 Fxx / 当前状态 / 负责人角色
前置任务及证据 / 本次要交付的文件和行为
验证命令 / E 编号及实测证据 / 提交 SHA
阻塞及解除条件 / 下一项能够执行的工作
```
