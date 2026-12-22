# GoCloud WebDAV

GoCloud 通过 `https://<域名>/dav/` 提供用户独立的文件树。REST 保留平铺列表和按 ID 下载，WebDAV 目录内的文件也出现在列表中。首版只运行一个 Go 实例。先在测试环境验证迁移，再切换有存量数据的服务。

支持 OPTIONS、PROPFIND、GET、HEAD、PUT、DELETE、MKCOL、COPY、MOVE、LOCK 和 UNLOCK。另支持 PROPPATCH 读写非根目录及文件的自定义属性。GET 和 PUT 的 ETag 使用完整内容摘要的无填充 Base64URL 编码，REST 中的 fileHash 仍是十六进制。客户端应将 ETag 作为包含引号的完整值传回。

## 在账户页连接同步应用

1. 部署并开启 WebDAV 后，通过 HTTPS 登录 GoCloud，打开 **Account → WebDAV**（`/file/account#webdav-title`）。页面显示当前站点的服务器地址和登录邮箱。用 **Copy** 分别复制这两项。
2. 在 **New sync folder** 输入 `Apps/阅读 备份`，点击 **Create folder**。GoCloud 会一次创建缺失的各级目录并自动选中最后一级。已有目录可以直接从 **Sync folder** 选择。每段最多 255 个 UTF-8 字节，授权目录最多 63 层，给文件留出一层空间。不能包含空段、点段、反斜杠或控制字符。遇到同名文件或锁冲突时整次创建回滚。WebDAV 的 MKCOL 仍只创建一级。
3. 在 **New app password** 输入应用或设备名。默认选 **Only the selected folder**，确认目录后点 **Create app password**。如需管理整个账户，主动选择 **All files**。生成的密码仅显示一次，点 **Copy password** 保存，再点 **Done**。
4. 在应用中填写网页复制的完整地址、登录邮箱和刚生成的应用密码。**地址末尾无需再加目录名**。测试连接并保存。多台设备要同步同一份数据，可以分别创建指向同一目录的密码。
5. **App passwords** 列出名称、授权路径和创建时间。密码丢失时先生成替代密码，再用 **Revoke** 撤销旧密码。撤销不会删除文件。授权目录改名或移动后，原密码跟随目录 ID。复制目录不会复制授权。删除或覆盖目录会一并撤销它及其子目录上的密码，同名重建也不会恢复。上传中撤销密码会阻止尚未进入提交事务的上传落盘到文件树。

例如，以下客户端都使用 `https://cloud.example.com/dav/` 和同一登录邮箱，各自写入名为 `sync.json` 的文件。

| 应用密码 | 授权范围 | 文件在 GoCloud 中的位置 |
| --- | --- | --- |
| 阅读器 | `Apps/阅读 备份` | `Apps/阅读 备份/sync.json` |
| 笔记 | `Apps/Notes` | `Apps/Notes/sync.json` |
| 个人电脑 | 全部文件 | `sync.json` |

账户超过 10,000 个目录时，页面提示手动输入路径。输入已有路径并点击 **Create folder** 可以复用该目录。受限密码只影响 WebDAV 客户端，网页和 REST 仍按登录账户管理文件。

## 启动与升级

在包含 `go.mod` 的 `goCloudStorage` 目录执行。新环境从 `.env.example` 创建 `.env`，替换示例中的所有占位值。保留已有环境的密码、JWT 密钥和存储桶配置。设置以下选项。

```dotenv
WEBDAV_ENABLED=true
WEBDAV_PREFIX=/dav/
WEBDAV_LOCK_BACKEND=memory
STORAGE_QUOTA_BYTES=0
```

- 未设置开关时，Compose 默认关闭 WebDAV。关闭入口后 REST 仍然维护目录映射和清理队列，已有数据库按顺序执行 002 和 003。迁移 003 给旧密码保留原有的全盘权限。
- `STORAGE_QUOTA_BYTES` 是每个用户的逻辑字节上限，默认 0 表示不限。复制和秒传计入新文件，覆盖按提交后的总量计费，移动同一个文件不重复计费。
- `deploy/Caddyfile` 已反向代理所有路径。部署到其他域名时更新站点域名，保留完整的 `/dav/` 路径、Host、Destination、If、Depth、Overwrite、Range 和请求体。已有 Dockerfile 可以编译这些包。Compose 仅在私有网络内为应用设置 `WEBDAV_TRUST_PROXY=true`，外部只能经 Caddy 访问。不要将 8080 映射到公网。直接运行 Go 时默认不信任转发头，须由受信任的 HTTPS 反代接入。
- 先准备可访问的 MinIO 桶和具备相应读写、分片及删除权限的应用凭据。现有 Compose 的 `minio` 是可选的授权镜像，需另设许可证、管理员凭据并使用 `--profile minio`。使用外部 MinIO 时改填其地址。测试环境独立，见文末。

**全新数据库** 由 `doc/table.sql` 初始化。确认域名解析和存储配置后执行以下命令。

```sh
docker compose config --quiet
docker compose up -d --build --wait
docker compose ps
```

**已有数据库** 先备份 MySQL 和桶，并暂停其他写入者。下例使用 Bash 和项目原有的 MySQL 容器。自动部署工作流同样先完成迁移再开放新版本流量。

```sh
set -e
docker compose build app
docker compose up -d --wait mysql redis
docker compose stop app
for migration in doc/migrations/001_file_list_indexes.sql doc/migrations/002_webdav.sql doc/migrations/003_webdav_scope.sql; do
  docker compose exec -T mysql sh -c \
    'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot "$MYSQL_DATABASE"' < "$migration"
done
docker compose up -d --wait
docker compose logs --tail 50 app
```

启动时按每批 500 条回填缺失的有效文件映射，已有路径保持不变。进程中断后可重跑。回填结束前应用不会监听端口，大型库需要预留维护时间。检查以下查询结果为零，并抽查旧文件 ID 的下载内容和 SHA-256。

```sql
SELECT COUNT(*) AS missing_entries
FROM tbl_user_file f
LEFT JOIN tbl_entry e ON e.user_file_id=f.id AND e.user_id=f.user_id
WHERE f.status=0 AND e.id IS NULL;
```

**回退** 时优先关闭 `WEBDAV_ENABLED` 并重建应用容器，保留文件映射。回退到仅支持 002 的版本前，必须停止应用和外部写入，备份数据库并执行 `doc/migrations/003_webdav_scope.down.sql`。该脚本撤销所有受限密码，再删除授权列，保留文件和原有全盘密码。禁止直接启动只识别全盘密码的旧版本，否则受限密码将获得全盘权限。重新升级后需重新创建已撤销的密码。

如需继续回退到尚未支持 WebDAV 的版本，提前排空 `tbl_object_gc`。执行 003 回退后，再执行 `doc/migrations/002_webdav.down.sql`。后者将三张表重命名为带 `_before_rollback` 后缀的备份表。恢复时停止旧版，把三张表改回原名，核对旧版期间变更的映射与残留对象，再执行 002 和 003 并重启。

## 用 API 创建应用密码

`GET /api/users/me/webdav` 返回启用状态，开启时还包含实际路径前缀及当前用户的可选目录。`POST /api/users/me/webdav/directories` 接收 JSON 路径并返回目录的 `id` 和 `path`。下例使用 jq 提取 ID，再用它申请受限密码。创建密码时省略 `scopeEntryId` 会授予全盘权限，显式传入 null、0、文件 ID 或其他用户的目录 ID 均会被拒绝。

使用现有账号登录 REST，凭登录 Cookie 管理密码。以下 Bash 示例不把用户密码写入命令行参数。请在私密终端运行，避免保存包含应用密码的响应。

```sh
BASE=https://your-domain.example
EMAIL=your-email@example.com
umask 077
JAR=$(mktemp)
trap 'rm -f "$JAR"' EXIT
read -rs -p 'GoCloud password: ' LOGIN
printf '%s' "$LOGIN" | curl -fsS -c "$JAR" --data-urlencode "email=$EMAIL" \
  --data-urlencode userPwd@- "$BASE/api/sessions"
unset LOGIN
curl -fsS -b "$JAR" "$BASE/api/users/me/webdav"
DIR_ID=$(curl -fsS -b "$JAR" -H 'Content-Type: application/json' \
  -d '{"path":"Apps/Reading"}' "$BASE/api/users/me/webdav/directories" | jq -er '.id') || exit 1
curl -fsS -b "$JAR" -H 'Content-Type: application/json' \
  -d "{\"label\":\"Reader\",\"scopeEntryId\":$DIR_ID}" "$BASE/api/users/me/app-passwords"
curl -fsS -b "$JAR" "$BASE/api/users/me/app-passwords"
```

创建接口只返回一次 `password`，同时返回 `id`。每个设备使用独立凭据。服务端用安全随机数生成高熵密钥，仅保存 SHA-256 摘要。列表仅含 ID、标签、授权目录 ID 和时间。列表中的 `scopeEntryId` 为 null 表示全盘权限。账号禁用或凭据撤销后，后续请求无法认证。撤销命令中的 42 替换为实际 ID。

```sh
curl -fsS -b "$JAR" -X DELETE "$BASE/api/users/me/app-passwords/42"
```

### 用 curl 验证文件读写

`curl -u "$EMAIL"` 会提示输入应用密码。以下命令在授权目录下再创建一个测试子目录，上传示例并读取部分内容。目录已存在时 MKCOL 返回 405。

```sh
DAV="$BASE/dav"
curl -i -u "$EMAIL" -X OPTIONS "$DAV/"
curl -i -u "$EMAIL" -X MKCOL "$DAV/venera"
curl -i -u "$EMAIL" -X PROPFIND -H 'Depth: 1' "$DAV/"
printf 'GoCloud' | curl -i -u "$EMAIL" -T - "$DAV/venera/check.txt"
curl -i -u "$EMAIL" -r 0-1 "$DAV/venera/check.txt"
curl -i -u "$EMAIL" -X DELETE "$DAV/venera/check.txt"
```

预期目录查询返回 207，首次上传返回 201，范围下载返回 206 和 `Go`。重复 PUT 返回 204。使用 `If-Match` 配合上一次读取的 ETag 可避免覆盖其他客户端的新版本。

### 客户端配置

**Venera** 可在账户页创建 `Apps/Venera`，为每台设备生成仅限该目录的密码。在 Venera 的 WebDAV 同步设置中，填写统一地址 `https://<域名>/dav/`、GoCloud 登录邮箱及对应的应用密码。测试并保存后，先备份本地数据，再由一台设备上传，确认成功后在另一台设备下载。使用旧全盘密码的客户端可继续沿用原地址。改用受限密码时，应绑定原来备份所在的目录，并从地址中去掉该目录后缀。


| 客户端 | 配置方法 |
| --- | --- |
| Windows 文件资源管理器 | 添加网络位置，填写完整 HTTPS 地址，用邮箱及应用密码登录。 |
| macOS Finder | 使用“前往 → 连接服务器”，输入 HTTPS 地址，选择注册用户。 |
| Cyberduck | 新连接选择 WebDAV HTTPS，填写域名、443 端口和路径 `/dav/`。 |
| rclone | 在 `rclone config` 新建 webdav 类型，vendor 选 other，通过交互提示填写 URL、邮箱、应用密码，运行 `rclone lsd <名称>:`。 |

以上客户端尚未逐一实测。401 时检查邮箱、应用密码和 `WWW-Authenticate`，403 时检查 HTTPS 和路径，404 时先确认父目录存在。每个来源 IP 在一分钟窗口内失败 15 次后返回 429。锁冲突返回 423，旧版本条件不满足返回 412，超出配额或递归限制返回 507。

## 请求处理与存储

```mermaid
flowchart TD
  C[Caddy HTTPS] --> R[REST Cookie + JWT]
  C --> W[WebDAV Basic + 应用密码]
  W --> A[x/net/webdav 与 FileSystem 适配器]
  R --> S[files 共享写入与用户锁]
  A --> S
  A --> D[db 文件树与元数据]
  R --> D
  S --> D
  D --> M[(MySQL)]
  S --> O[storage]
  A --> O
  O --> B[(MinIO)]
  R --> K[(Redis 分片会话)]
```

- `webdav.Wrap` 在 ServeMux 清理路径前检查 URL。只解码一次，拒绝点段、反斜杠、编码分隔符和非法目标。COPY/MOVE 的目标必须是同一主机的 HTTPS 地址或以当前 DAV 前缀开头的绝对路径。所有查找均带当前用户 ID。
- `tbl_entry` 以用户、父目录和区分大小写的名称唯一定位资源。根目录 ID 为 0。目录的 `user_file_id` 为空，文件项关联 `tbl_user_file.id`。自定义属性随条目持久化。REST 重名时优先保留原名，仅给冲突项分配稳定别名，如 `报告 (42).pdf`。删除第一份后不重新编号。原 ID 和 REST 下载名不变。
- `tbl_app_password` 关联已有用户，`scope_entry_id` 以外键绑定目录并在目录删除时级联撤销。受限查询从目录 ID 开始，锁校验使用账户真实路径，返回的锁路径与 href 使用客户端可见路径。`tbl_object_gc` 是持久化清理队列。`tbl_file.file_sha` 仍然唯一，实际引用由 `tbl_user_file` 的关联记录决定。REST 和 WebDAV 共用同一存储桶。
- `golang.org/x/net/webdav` 处理 XML、多状态响应、属性和锁协议。FileSystem 的 Stat、OpenFile、Mkdir、RemoveAll、Rename 对应目录查询、读写及事务变更。File 实现 Read、Seek、Write、Close、Stat、Readdir。PROPFIND 批量读取每个目录，并在请求内缓存元数据。GET 通过 `http.ServeContent` 和 MinIO Range 获取内容，HEAD 只读元数据。

### PUT 与失败恢复

```mermaid
sequenceDiagram
  participant C as 客户端
  participant W as WebDAV
  participant S as 共享文件服务
  participant D as MySQL
  participant O as MinIO
  C->>W: PUT 文件流
  W->>W: 限量临时文件并计算 SHA-256
  W->>S: 完整接收后提交
  S->>D: 查询内容哈希
  alt 已有内容
    S->>O: 校验对象大小
  else 新内容
    S->>D: 登记待确认的唯一对象键
    S->>O: 流式上传
  end
  S->>D: 事务中复核所有权、锁、版本及配额
  S->>D: 原子切换文件关系并记录待清理对象
  D-->>S: 提交结果
  S-->>W: 返回创建或覆盖结果
  W-->>C: 201 或 204
  W->>W: 关闭并清理临时文件
```

适配器只在完整读取请求体后执行提交，Close 可重复调用且只负责释放资源。上传失败时旧版本保留。若提交回执丢失，客户端应重新读取路径和 ETag 判断最终状态。成功采用新对象的事务同时删除清理记录，重复上传、事务回滚及最后一份引用删除后的对象交给后台回收。每 15 秒最多处理一批 100 条，删除前再次核对物理地址，失败后约一分钟重试。进程启动时恢复未完成的上传记录。分片完成保留 25 小时的回收宽限期，覆盖 Redis 会话重试窗口。

### COPY、MOVE 和文件锁

```mermaid
sequenceDiagram
  participant A as WebDAV 客户端
  participant G as 单实例共享锁
  participant R as REST 客户端
  participant D as MySQL
  A->>G: LOCK 文件或目录
  G-->>A: Lock-Token
  R->>G: 按 ID 改名或删除
  G-->>R: 423 Locked
  A->>G: MOVE 携带 If 和 Destination
  G->>D: 复核路径并在事务内移动
  D-->>G: 提交
  G-->>A: 201 或 204
```

COPY 新建元数据引用。MOVE 保留源 ID，更新父目录或名称。覆盖已有目标在一次事务内执行。DELETE 递归处理整个目录。任一写入发生冲突时回滚。按用户隔离 `NewMemLS`，REST 和 WebDAV 在锁校验至提交期间使用同一互斥保护。支持独占和共享写锁。深度无限的目录锁覆盖所有后代。两个设备若共用同一账号，操作已加锁的资源时仍需提交适用的锁令牌。锁令牌只在本进程有效，超时最长一小时，可用空请求体的 LOCK 和 If 续期。重启后需要重新申请。多实例部署前必须更换共享锁后端。

### 资源边界

单次 DAV PUT 上限 5 GiB，最多四个并行暂存写入。临时文件使用系统临时目录并在请求结束后移除，应为容器预留所需磁盘空间。限制路径深度 64、单段 255 字节、单次递归约 10,000 项、自定义属性编码后每项 32 KiB。虚拟根目录不可删除、移动或写自定义属性。PROPFIND 的属性缓存设有容量限制。旧版本的本地文件按原有记录读取，新内容统一进入 MinIO。

## 修改文件

| 功能 | 路径 |
| --- | --- |
| 路由和依赖 | `main.go`、`go.mod`、`go.sum` |
| 账户设置 | `static/view/account.html`、`static/assets/controllers/webdav.js`、`static/assets/styles.css` |
| 协议和认证 | `webdav/handler.go`、`auth.go`、`conditions.go`、`filesystem.go`、`file.go`、`lock.go`、`properties.go` |
| 两端共享事务与存储 | `files/service.go`、`files/locks.go`、`files/objects.go`、`storage/s3.go`、`handler/handler.go`、`handler/upload.go`、`handler/mpupload.go` |
| 数据访问与迁移 | `db/apppassword.go`、`db/directory.go`、`db/userfile.go`、`db/write.go`、`doc/table.sql`、`doc/migrations/002_webdav.sql`、`002_webdav.down.sql`、`003_webdav_scope.sql`、`003_webdav_scope.down.sql` |
| 配置与交付 | `.env.example`、`compose.yaml`、`.github/workflows/deploy.yml`、`docs/webdav.md` |
| 验证 | `db/directory_test.go`、`files/locks_test.go`、`webdav/handler_test.go` |

## 开发阶段验证结果

本次新增目录授权在独立 MySQL 8.4、Redis 7、MinIO 和本地 HTTPS 环境执行了 85 次请求，覆盖旧密码兼容、目录权限、同名文件、锁、递归查询、覆盖和删除、上传中撤销及跨账户拒绝。Chrome 在 1380 和 375 像素宽度下完成账户页操作，关闭服务的界面使用模拟响应验证。以下为基础 WebDAV 版本的历史验证记录。

- Go 1.26.4 下的单元测试、竞态检测、静态检查、Linux amd64 编译和 Compose 配置检查通过。
- 独立 MySQL 8.4、Redis 7 和 MinIO 上的集成测试通过。覆盖 REST 普通上传、秒传、分片上传、重名回填、两端读写、锁冲突、并发去重、配额、18 MiB 流式传输、短请求体、MySQL 事务回滚、MinIO 错误、对象回收和离线降级再升级。
- curl 经 Caddy 2.11.4 HTTPS 完成 PUT、MOVE、Range 和 PROPFIND。Litmus 0.13 实际执行 103 项，基础 16、复制移动 13、属性 30、锁 41、HTTP 3，均通过。Litmus 在 HTTPS 下跳过了另一个 `expect100` 用例，独立 curl 测试收到 `100 Continue` 和 `201 Created`。
- 测试使用本机隔离容器和临时证书。尚未验证生产环境、五种目标客户端、5 GiB 边界、故障瞬间丢失提交回执或生产负载下 REST 性能。上述结果只覆盖已测场景。

## 运行单元测试

在项目根目录执行以下命令，检查文件别名、锁、路径校验、条件请求和资源释放等行为。

```sh
go test ./...
go test -race ./...
go vet ./...
```

上面的集成测试和 Litmus 结果来自开发阶段的隔离环境。独立测试环境已移除。部署后可按本文的 curl 示例验证基本读写。
