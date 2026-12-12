# Windows 综合一键部署

运行前请手动安装并启动 Docker Desktop，确认 `docker info` 和 `docker compose version` 可正常执行。

> 迁移提示（重要）：如果机器上仍运行从旧 `sub2api-main` 目录启动的主栈，请在旧目录仍存在时先运行当前工程的 `一键部署.bat`，确认 `C:\ProgramData\Sub2API\runtime` 下的配置、三个数据目录和容器健康状态都已就绪，再删除旧目录。旧目录删除后，脚本无法从已停止或不完整的旧栈恢复原配置；删除旧目录不是迁移步骤。

## 使用方式

在仓库根目录双击：

```text
一键部署.bat
```

用户只需要运行这一个入口。请保留当前 Git 工程中的完整部署目录：

```text
一键部署.bat
deploy-all.bat
deploy-all.ps1
deploy\windows\
rate-sync\
priority-sync\
monitoring\
scripts\
tools\docker-cleanup\
```

入口会先以管理员权限运行主服务部署管理器，再部署三个扩展；主服务和扩展均来自当前 Git 工程中的脚本，不依赖已经删除的旧工程目录。

首次全新部署完成后：

```text
访问地址：http://本机IP:18080
管理员：admin@sub2api.local
初始密码：admin123456
```

初始密码只在空数据库首次初始化时写入，登录后请立即修改。

## 自动流程

- 只检查 Docker CLI、Docker Compose 和 Docker 引擎状态
- 不安装、启动或升级 Docker，不启用 WSL，不修改 Windows 服务或新建计划任务
- 自动停用旧安装器遗留的 `Sub2API Auto Start` 任务；只处理调用 `C:\ProgramData\Sub2API\manager\AutoStart.ps1` 的任务，正在运行时先停止它再继续部署
- 第一次运行直接部署最新正式版。优先查询 GitHub Releases，失败后按镜像源顺序查找最高的三段数字版本标签，每次查询限时 8 秒
- 已部署时显示 Docker 版本、Sub2API 当前版本和目标版本
- 检测到新版本时询问 `y/N`；确认后先创建完整备份，再升级 Sub2API 应用容器
- 未升级时自动启动或修复当前主栈，随后继续部署三个扩展；单独打开管理器仍保留启动、回退菜单
- 主服务升级不替换 PostgreSQL 或 Redis；三个扩展每次重新构建并启动
- 部署与升级直接使用正式版 Docker 镜像，不要求安装 Git，也不需要 `git pull`
- Sub2API 优先复用版本匹配的本地镜像。下载按 [ImageMirrorRepositories](modules/Common.ps1) 的顺序尝试南大、1Panel、DockerProxy、DaoCloud、毫秒镜像，最后尝试官方 GHCR。下载失败、超时或版本校验失败时自动换源，验证通过后使用官方镜像名
- PostgreSQL 和 Redis 优先使用官方镜像源，下载失败时尝试 DaoCloud。发现旧版目录型 Compose 部署时会保留原目录并安全接管
- 升级前保存应用镜像以及 PostgreSQL、Redis、配置和应用数据的一致性快照
- 升级失败时自动恢复升级前备份
- 同一个入口支持选择历史备份进行回退；回退前会再次备份当前状态

主服务管理器完成后，综合入口会继续部署 `rate-sync`、`priority-sync` 和 `monitoring`。单独运行各目录下的 `deploy.bat` 仍只更新对应扩展，并要求主服务和 PostgreSQL 已经运行。

扩展构建前会为现有容器使用的镜像保存带 UTC 时间的自动回滚标签。再次保存同一版本时，先创建新标签，再移除旧自动标签，刷新保留期且不累积重复标签；手工标签不受影响，构建失败仍保留旧镜像。

## 客户端与模型门禁

门禁配置在 Git 工程的 `deploy/windows/policy-gateway/config.json`，一键部署或启动时会同步到 `C:\ProgramData\Sub2API\runtime\policy-gateway\config.json`。`enabled` 是总开关：设为 `false` 时不加载门禁 Compose 文件、不启动门禁容器，Sub2API 继续直接使用 `18080`。

规则放在 `rules` 数组中，每条规则都可以独立启用或停用：

```json
{
  "name": "claude-code-only-claude",
  "enabled": true,
  "action": "allow_models",
  "client_user_agent_patterns": ["(?i)^claude-cli/"],
  "model_patterns": ["(?i)^claude-"],
  "reject_status": 403
}
```

- `action: "deny"`：客户端和模型同时匹配时拒绝请求。
- `action: "allow_models"`：客户端匹配时，只允许模型匹配 `model_patterns`；其他模型拒绝。
- `client_user_agent_patterns` 和 `model_patterns` 都是 Go 正则表达式，可在 `rules` 中配置多条规则。

例如，同时限制 Claude Code 只能用 Claude 模型，并禁止另一种客户端使用 GPT 模型：

```json
{
  "enabled": true,
  "rules": [
    {
      "name": "claude-code-only-claude",
      "enabled": true,
      "action": "allow_models",
      "client_user_agent_patterns": ["(?i)^claude-cli/"],
      "model_patterns": ["(?i)^claude-"],
      "reject_status": 403
    },
    {
      "name": "block-example-client-gpt",
      "enabled": true,
      "action": "deny",
      "client_user_agent_patterns": ["(?i)^example-client/"],
      "model_patterns": ["(?i)^gpt-"],
      "reject_status": 403
    }
  ]
}
```

同一请求会检查所有匹配的规则，任一规则拒绝即返回 `403`；同一客户端可用的多种模型应放在同一条 `allow_models` 规则的 `model_patterns` 数组中。客户端识别依赖请求中的 `User-Agent`，可被自行修改，适用于客户端类型约束，不作为身份鉴权。客户端继续访问原来的 `18080`，不需要修改地址或增加配置；规则只在门禁启用并重新运行部署入口后生效。

## 数据位置

```text
C:\ProgramData\Sub2API\
├── runtime\     # .env、Compose 和全部持久化数据
├── backups\     # 升级及回退备份，默认保留最近 5 份
└── logs\        # 管理器日志
```

升级和回退不会执行 `docker compose down -v`，也不会删除 Docker 数据卷。备份使用停止容器后的物理数据快照，以便数据库迁移后仍能完整回退。成功完成部署操作后，安装器会清理超过最近 5 份的旧备份，并同步删除对应的本地备份镜像标签；清理失败只记录警告，不影响已完成的升级或回退。

仅删除容器或重装 Docker 不会重置端口和管理员密码，因为运行配置与数据仍保留在 `C:\ProgramData\Sub2API\runtime\`。需要全新部署时，请先停止容器并将 `C:\ProgramData\Sub2API\` 重命名为备份目录，再重新运行一键部署。

每次运行的完整输出保存在 `C:\ProgramData\Sub2API\logs\manager-时间.log`。提权或管理器启动失败时，另见同目录下的 `bootstrap.log` 和兼容日志 `manager.log`。

容器使用 `restart: unless-stopped`。需要开机自动运行时，请在 Docker Desktop 中自行启用登录后启动。登录后由 Docker 恢复已部署的容器，不再重复执行旧安装器的 Compose 命令；手动停止的容器需要重新运行一键部署才能恢复自动启动。

门禁开关修改后运行一键部署：开启时只由门禁占用 `18080`，关闭时先移除门禁容器，再由 Sub2API 直接使用 `18080`。重启沿用 ProgramData 中已部署的配置，不依赖 Git 工程，也不会在开机时升级、构建镜像或同步配置。

## Docker 清理

综合一键部署在全部服务部署成功后自动清理旧镜像和构建缓存；部署失败时跳过，清理失败只警告。不需要每周自动化或新增计划任务，独立入口和保留规则见 [Docker 清理工具](../../tools/docker-cleanup/README.md)。
