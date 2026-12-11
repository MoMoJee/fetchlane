# 首版工程基线与开工步骤

> 2026-12-12 · 已选型，待实施 · [执行手册索引](index.md)

## 技术栈

| 层 | 选型 | 锁定方式与用途 |
|---|---|---|
| 后端 | Go 1.27.5，`net/http`、`encoding/json`、`log/slog` | `go.mod` 的 `go` 与 `toolchain`，CI 同版本，`go.sum` 入库。应用启动、API、管理 CLI 与工作进程由同一可执行文件提供。 |
| 数据库 | SQLite，`database/sql` + `modernc.org/sqlite` 纯 Go 驱动，SQL 迁移 | 锁驱动版本与内置 SQLite 版本。使用本地持久卷、WAL、`synchronous=FULL`、每连接启用外键及有限忙等待。短事务、单写队列，外部网络和文件传输在事务外。 |
| 前端 | React 19、TypeScript 5.9 strict、Vite 8、Node.js 24.24.0 LTS、npm 11 | Node 版本写入版本文件和 CI，npm 精确版本写入 `packageManager` 并检查。前端运行和构建依赖使用精确版本及 `package-lock.json`。 |
| 前端路由、数据与样式 | React Router 7、TanStack Query 5、CSS Modules 与 CSS 变量 | 按页面路由拆分；服务端状态集中由 Query 管理，共用 API 请求层。样式实现桌面与窄屏。表单用 React 与 HTML 原生能力，发布首版中文界面。 |
| 接口 | OpenAPI 3.0.3，`openapi-typescript` v7 生成前端类型，`fetch` 实现请求 | `api/openapi.yaml` 为 Web、外部 API 和测试共用契约。`lossless-json` 保留原始数值错误码的字面精度。生成文件入库且由 CI 检查重生成差异。 |
| 身份 | OIDC Authorization Code + PKCE，`coreos/go-oidc/v3` 与 `golang.org/x/oauth2`；本地口令用 Argon2id | Go 端处理回调、会话与授权。OIDC 平台参数由运维注入，浏览器使用同源 HttpOnly 会话；程序调用以既有用户的 API Token 认证。 |
| 测试 | Go `testing`、`httptest`、Vitest 4、React Testing Library、MSW 2、Playwright Test | Go 集成使用实际 SQLite、临时卷与受控下载源。前端用 MSW 复现 API 边界，Playwright 联合测试走实编译 UI、Go 和测试下载器。 |
| CI 与发布 | GitLab CI，Linux 为主验，Windows 做开发兼容检查；生产为同源 Go 服务 | 提交精确工具版本和锁文件。发布先编译 SPA，再嵌入 Go 二进制，随二进制交付 SHA-256、构建信息、迁移和验收说明。 |

Go 和 Node 起步版本已核对。F01 按下文指定主版本解析补丁、锁定全部实际版本，并在 Linux 与 Windows 验证安装、生成与构建。如有依赖冲突，优先在约定主版本内调整，将变更和验证写入同一任务。 [Go 发布记录](https://go.dev/doc/devel/release) · [React 版本](https://react.dev/versions) · [Vite 8](https://vite.dev/blog/announcing-vite8) · [Node.js 24.24.0 LTS](https://nodejs.org/en/blog/release/v24.24.0) · [SQLite WAL](https://sqlite.org/wal.html) · [Go SQLite 驱动](https://pkg.go.dev/modernc.org/sqlite)

## 文件落点

| 路径 | 维护内容 |
|---|---|
| `cmd/fetchlane/` | `serve`、`version`、`config check`、`migrate status/apply`、`user create/disable/reset-password` 和 `backup create/verify/restore` 的入口。 |
| `internal/config/`、`config/` | 类型化配置、分层合并和校验，`config/defaults.json` 保存通用应用初值。 |
| `internal/store/`、`internal/store/migrations/` | SQLite 连接、迁移、事务边界、查询与恢复。 |
| `internal/httpapi/`、`internal/identity/` | API 路由、响应、身份、权限、CSRF 和审计。 |
| `internal/tasks/`、`internal/scheduler/` | 任务状态、派发、配额、取消、重试与对账。 |
| `internal/downloaders/` | 契约和能力声明，测试下载器、迅雷、百度网盘、可选 aria2 分目录。 |
| `internal/storage/`、`internal/archive/`、`internal/metrics/` | 暂存、原子交付、Range、保留、ZIP 和采集。 |
| `api/openapi.yaml` | 操作 ID、请求、响应、错误、状态和分页契约。 |
| `web/` | npm 工程、`src/app`、`src/features`、`src/api`、样式、Playwright。生产构建输出 `web/dist`，由 `web/embed.go` 嵌入。 |
| `testdata/`、`tests/` | 无凭据的合成样本、Go 故障注入及测试入口；大文件在验收时按种子流式生成或使用已知来源。 |
| `.gitlab-ci.yml` | 工具链、格式与依赖、单元、数据库与故障集成、浏览器以及发布构建。 |

## 按顺序执行的第一张任务

1. 从当前提交以 `git switch -c codex/first-release-bootstrap` 建实施分支。确认 `go version`、`node --version`、`npm --version`。工具缺失时通过团队许可的分发方式安装所选版本，再继续。用命令回显确认实际生效的版本。
2. 建立 `api/openapi.yaml`，先定义 `/healthz`、`/readyz` 与 `/api/v1/version`。版本 API 在开发环境可查，在生产仅返回版本和构建标识。创建 Go 模块、Go 入口、配置和 HTTP 路由。建 `web/` 的 React + TS 工程、`/login`、应用外壳与 404。先让首页或登录页显示构建版本并验证 API 同源请求。
3. 固定 npm 脚本 `typecheck`、`lint`、`test:unit`、`api:generate`、`build`、`dev`、`browser:install`、`test:e2e`。仅提交工具配置、包清单、锁文件、源码和生成类型。构建目录、测试数据库、浏览器结果、凭据及本地覆盖配置按 `.gitignore` 排除。
4. 建 CI 的 Web 构建、Go 测试和发布构建顺序。先执行 Web 构建，再运行引用嵌入资源的 Go 测试。Linux 干净检出搭配 Windows 本地开发复跑。React 深链接刷新命中 SPA，API 未知路径仍返回 API 404，静态资源缺失返回 404。
5. 按下面命令从干净检出验证。CI 保存版本、测试报告与构建标识，把实际结果写回 F01，再提交下一张任务。命令中用尖括号代替现场值时，由执行人员替换为自己的测试参数。

```text
npm --prefix web ci
npm --prefix web run api:generate
git diff --exit-code -- web/src/api/generated.ts
npm --prefix web run typecheck
npm --prefix web run lint
npm --prefix web run test:unit
npm --prefix web run build
go fmt ./...
git diff --exit-code -- '*.go'
go vet ./...
go test ./... -count=1
go build -trimpath -o dist/fetchlane ./cmd/fetchlane
```

`dist/fetchlane` 为 Linux 示例，Windows 本地产物命名为 `dist/fetchlane.exe`。Linux CI 加跑 `go test -race ./... -count=1`。工具安装完的首次代码提交可运行 `go fmt` 统一格式，验证时比较构建前后是否产生格式差异。完整浏览器与验收命令见 [测试运行手册](verification.md)。

## F01 初始化命令和 npm 脚本契约

在干净分支以公开仓库标识初始化 Go 模块。新建 `web` 目录，用 `npm init -y` 初始化包后设 `private`，再装依赖。下列版本选择器用于第一次初始化，`--save-exact` 把解析结果落入包清单；后续检出统一用 `npm ci`。首次运行先创建 `web` 和 `dist` 目录，再进对应目录执行。

```text
go mod init github.com/MoMoJee/fetchlane
go mod edit -go=1.27.5 -toolchain=go1.27.5
cd web
npm init -y
npm pkg set private=true --json
npm install --save-exact react@19 react-dom@19 react-router@7 @tanstack/react-query@5 lossless-json
npm install --save-dev --save-exact typescript@5.9 vite@8 @vitejs/plugin-react@6 @types/react@19 @types/react-dom@19 openapi-typescript@7
```

| 脚本 | 实现命令或执行要求 |
|---|---|
| `dev`、`build` | `vite`、`vite build`，输出 `web/dist`，在生产构建前验证 OpenAPI 类型。 |
| `typecheck`、`lint` | `tsc --noEmit`、`eslint .`，将 ESLint 与 TypeScript 配套插件锁入开发依赖。 |
| `api:generate` | `openapi-typescript ../api/openapi.yaml -o src/api/generated.ts`，由 npm 从 `web` 执行。 |
| `test:unit` | `vitest run`，配置 React Testing Library 和 DOM 环境依赖。 |
| `browser:install`、`test:e2e` | `playwright install chromium firefox`、`playwright test`，新机器首次装浏览器；F16 前逐步填充测试，不将空测试当完成。 |

完成源码后，分别用 `npm --prefix web run dev` 和 `go run ./cmd/fetchlane serve --listen 127.0.0.1:8080` 运行本地前后端。F01 实现 `--listen` 并将 Vite 的本地 API 代理指到该监听端口；F02 接入完整 `--config` 与就绪校验。浏览器访问 Vite 开发 URL，编译产物验证使用 Go 提供的同源 URL。 [OpenAPI 类型生成 CLI](https://openapi-ts.dev/cli)

## 启动与配置契约

- 生产由 `fetchlane serve --config <配置文件>` 启动同源服务。开发用相同启动入口配合 `npm --prefix web run dev`，Vite 代理 `/api`、`/auth`、`/healthz` 和 `/readyz` 到本地 Go，浏览器保持单一来源。测试模式绑定回环，以受控身份、目录和下载器夹具启动。
- 加载顺序为内建默认值、运维提供的非秘密配置、环境覆盖。严格解析、拒绝未知字段和无效范围。所有私有入口、卷路径、账号或密钥由受控配置和凭据通道提供。`config check` 显示有效字段及其来源，输出隐藏凭据。测试配置由夹具生成，真实配置及其模板遵循 [部署说明](../../operations/deployment.md)。
- `server` 声明监听、公共来源与代理信任，`database` 声明 SQLite 路径，`identity.oidc` 声明 issuer、client 和回调，`storage` 声明暂存、持久卷、最低保留空间、预算与水位，`scheduler` 声明平台与用户策略，`downloaders` 声明实例、槽位、来源约束和凭据引用，`recovery` 声明检查点。既有默认值以 [默认配置](../../../config/defaults.json) 为准。水位须满足恢复低于停止派发，两者均小于可用容量。配置加载时校验单位、卷可写性和数值范围。
- `/healthz` 判断进程健康。`/readyz` 检查数据库和迁移、卷挂载、写入、初始恢复以及入口可服务性；单个下载器失效报告实例不可用并暂停该后端派发，已经完成的文件仍可访问。健康响应只暴露探测结论，详细状态走管理员接口。
- 运行状态变更统一携带 `request_id`，任务和审计关联稳定的 `task_id`。日志使用结构化字段。采集耗时、队列和错误来源，敏感数据走受控诊断。
