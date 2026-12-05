# Sub2API Ops

独立管理 Go / Vue 3 应用，用于锁定 Sub2API 官方稳定版、应用源码插件并通过 GitHub Actions 构建和发布应用镜像。管理端独立运行，默认使用批量插件策略和手动版本更新。日常操作不需要 AI、AI API Key 或 AI 会话。

## 首次配置

1. 新建一个独立的私有 GitHub 仓库，将本项目完整推送到默认分支。GitHub Console 的 Actions 页面必须识别到两个工作流。插件源码和锁文件会进入该私有仓库的 `build-inputs/` 提交历史。密钥请放在运行时配置中。
2. 默认发布到 `ghcr.io/<owner>/<repository>-custom`。如需指定其他目标，设置仓库变量 `SUBOPS_IMAGE`。允许这个仓库发布该 GHCR 包。为管理端创建仓库专用令牌，授予该独立仓库的 Contents 写入与 Actions 写入权限。实际镜像发布使用作业的 GHCR 权限。
3. 首次提交示例构建文件到 `main` 会触发示例构建、隔离环境启动与 PostgreSQL 备份恢复验证，同时发布管理端镜像。之后也可以手动触发 `Publish management image`。在日志摘要复制管理端镜像的 `ghcr.io/…@sha256:…` 引用。正式服只需拉取管理端与应用镜像。
4. 将 `.env.example` 复制为管理端自己的 `.env`。填写 `OPS_MANAGER_IMAGE`、`OPS_BUILD_REPO`、`OPS_IMAGE`、`OPS_SANDBOX_IMAGE`。沙箱镜像需使用 Linux AMD64 的 Python 镜像摘要，例如从 `docker buildx imagetools inspect python:3.12-alpine` 获取。配置 Compose 项目、服务名、健康检查地址与备份文件。正式接管和替换前保持 `OPS_ALLOW_DEPLOY=false`。
5. 在管理端宿主机的 `OPS_SECRETS_DIR` 中置入 `admin-token` 与 `github-token` 文件，仅允许管理员读取。生成管理端令牌可用 `openssl rand -hex 32`。为私有 GHCR 在 Docker 客户端配置目录中保存只读拉取凭据，管理端通过 `OPS_DOCKER_CONFIG_DIR` 以只读挂载访问。系统使用 Docker Socket 管理指定的 Compose 项目，管理端和宿主 Docker 的访问权限等同于宿主运维权限。默认的 `127.0.0.1:8787` 可通过受保护的代理访问，代理域名在 `OPS_ORIGIN` 中配置。
6. 运行 `docker compose up -d` 并用管理令牌登录。先检查测试 Compose 安装。设置 `OPS_ALLOW_DEPLOY=true` 并重建管理端后，使用「接管安装」登记目标。生产地址、项目名和文件路径为可配置项。项目示例使用 `/opt/sub2api-deploy`、`sub2api-deploy`、`127.0.0.1:18080/health`。

已有受管 Compose 项目需以其原有单个 Compose 文件及同一工作目录运行。接管时平台核对运行中的项目、服务配置哈希和应用健康。现有容器镜像会被添加本地保留标签。日常部署生成单独的 `docker-compose.ops.yml`，向应用服务追加插件设置挂载，预拉取不可变镜像并只重建应用容器。域名、HTTPS、数据库和 Redis 继续由原配置管理。

## 开始使用

- 将 `examples/manifest.yaml` 和 `examples/ADMIN-NOTE.md` 打包到一个 ZIP 的根目录。上传后启用，创建指定官方版本的构建，并在「部署」中检查进度。插件文档见 [PLUGINS.md](PLUGINS.md)。
- 官方版本自动化可选手动、自动构建后批准部署、自动构建和部署。插件策略支持立即、批量和按时区每日定时。夜间单次部署可在构建页面指定具体时间。
- 控制面与现有网关分别运行。构建输入和日志资料可用于审计。失败的构建在部署前结束。宽松策略会记录排除项和关联依赖。
- PostgreSQL 使用自定义格式逻辑备份并调用 `pg_restore --list` 校验格式。每次部署备份原 Compose、受管覆盖和 `OPS_BACKUP_FILES` 显式列出的文件。默认保留十份最近备份，可用 `OPS_RETAIN_BACKUPS` 修改。插件包和构建记录默认保留，需要时在独立仓库和 GHCR 配置长期保留政策。
- 应用健康检查失败时，系统比较迁移文件摘要、PostgreSQL schema 与迁移记录。已记录双方回滚安全且检查相符时，平台恢复前一个镜像。无安全依据时，停止失败应用并记录恢复原因，保留现有数据库。管理员可在隔离库用 `pg_restore --exit-on-error --dbname <staging-db> <database.dump>` 验证恢复，评估备份后新交易，再制定生产恢复步骤。完成恢复后通过运维页面校验镜像引用和健康，解除锁定。
- `OPS_WEBHOOK` 可接收故障和排除报告，正文为含 `text` 字段的 JSON。

## REST、CLI 和 MCP

REST 和 MCP 使用 `Authorization: Bearer <token>`。在设置页可为外部工具生成独立、可撤销的令牌。外部令牌可管理安装、构建、部署和回滚。根令牌负责管理其他令牌和下载数据库备份。

```bash
subops api GET /api/upstream
subops upload ./example.zip
subops api PATCH /api/plugins/example-admin-note '{"enabled":true,"policy":"strict"}'
subops api POST /api/builds '{"tag":"v0.2.25"}'
subops api GET /api/status
subops api POST /api/deployments '{"build_id":"<successful-build-id>"}'
```

CLI 用 `OPS_API_URL` 指定地址，令牌从 `OPS_ADMIN_TOKEN_FILE` 或 `OPS_ADMIN_TOKEN` 读入。第三方 MCP 客户端可连接 `https://<operations-host>/mcp`，并通过其支持的 Bearer 配置发送令牌。例如支持 `bearer_token_env_var` 的 Codex 客户端可使用：

```toml
[mcp_servers.sub2api_ops]
url = "https://ops.example.net/mcp"
bearer_token_env_var = "SUBOPS_AGENT_TOKEN"
```

平台公开 MCP 工具、REST JSON 和包文档。ChatGPT Work 的真实连接取决于租户支持的自定义 MCP 与认证机制。仅支持 OAuth 的客户端需额外的 OAuth 接入，当前服务提供 Bearer 认证。

## 开发与当前范围

依赖 Go 1.24 和 Node.js 24。执行 `npm --prefix web ci`、`npm --prefix web run build` 以及 `go build -buildvcs=false -o subops .` 可构建管理端。应用镜像构建应在 Actions 执行。

当前版本锁定源码 commit、插件 ZIP 摘要、执行顺序、构建参数和脚本沙箱镜像；产物记录 workflow commit、runner 版本与 GHCR 镜像摘要。上游 Dockerfile 的基础镜像标签和外部依赖仍可能变化，记录可用于追溯，但当前版本没有跨时间的逐字节重构保证。恢复库演练、独立服务部署、GHCR 清理、连续日志推送与 OAuth 产品适配仍需单独实现或验证。

技术参考：

- [Sub2API 官方仓库](https://github.com/Wei-Shaw/sub2api)
- [GitHub Actions 工作流分发 API](https://docs.github.com/en/rest/actions/workflows?apiVersion=2026-03-10)
- [Docker Buildx 容器驱动](https://docs.docker.com/build/builders/drivers/docker-container/)
