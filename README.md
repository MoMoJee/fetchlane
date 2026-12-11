# FetchLane（荟下载）

FetchLane 是规划中的多用户大文件下载服务。使用者可以通过 Web 面板或 API 提交下载、查看进度、取回文件和申请服务端打包。平台把任务交给可插拔的下载器，并管理账号、文件归属、缓存、保留期限和资源用量。

项目处于文档初始化阶段，应用、下载器适配和部署尚未开始。目前可审阅首版需求和设计，没有应用启动命令。首版以迅雷加速、百度网盘真实授权、大文件落盘和恢复实测作为发布条件。

- [文档索引](docs/index.md)
- [首版需求与验收](docs/requirements.md)
- [架构设计](docs/architecture.md)
- [首版执行手册](docs/plan/first-release/index.md)
- [首版验收](docs/acceptance.md)
- [部署与运维入口](docs/operations/index.md)

项目协调者负责校验和发布仓库，管理私有 GitLab 项目与公开 GitHub 仓库的同步。私有部署登记由部署人员按 [部署说明](docs/operations/deployment.md) 查找。[GitHub 公开仓库](https://github.com/MoMoJee/fetchlane)

项目采用 [MIT 许可证](LICENSE)。下载器依赖及其运行环境遵循各自许可。
