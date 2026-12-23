# 部署到 Google Compute Engine

适用于全新的 Ubuntu 或 Debian VM，使用第一块网卡的公网 IPv4。MinIO、MySQL 和 Redis 全部运行在这台 VM 上。文件内容保存在 Docker 的 `minio_data` 数据卷中，账号和文件记录保存在 `mysql_data` 中。无需配置外部存储或导入旧数据。

## 首次部署

1. 在 Google Cloud 控制台的 **VPC network → IP addresses** 将 VM 的临时外部 IPv4 [保留为静态地址](https://cloud.google.com/compute/docs/ip-addresses/configure-static-external-ip-address)。确认[防火墙规则](https://cloud.google.com/firewall/docs/using-firewalls)允许公网访问这台 VM 的 TCP 80、443。保留现有 SSH 通道，数据库和应用端口无需对公网开放。
2. 确认磁盘有足够空间容纳文件、数据库和 Docker 镜像。MinIO 在 Docker 内网提供服务，无需对公网开放 9000 或 9001。
3. 打开 **Compute Engine → VM instances → SSH**，通过[网页 SSH 的上传按钮](https://cloud.google.com/compute/docs/instances/transfer-files)上传 `gocloud-gcp-minio.tar.gz`，然后执行下方命令。如果 VM 上已有包含这些改动的仓库，直接在仓库根目录执行最后一行。

```bash
cd ~
tar -xzf gocloud-gcp-minio.tar.gz
cd gocloud-gcp
bash deploy/gcp.sh
```

脚本通过 sudo 安装 Docker 和 Compose，向部署用户授予 Docker 权限，并将源码同步到 `/opt/gocloudstorage`。此目录专用于应用，同步会移除多余文件，请将备份放在别处。首次运行从 [GCE 元数据](https://cloud.google.com/compute/docs/metadata/predefined-metadata-keys)获取公网 IP，自动生成数据库密码、JWT 密钥、MinIO 管理员和应用凭据。配置保存在该目录的 `.env`，权限为 600。再次运行会复用配置。

脚本通过 `COMPOSE_FILE` 加载 `compose.gcp.yaml`。初始化容器 `minio-init` 会创建私有桶 `cloud-storage` 并授权应用账号。该容器正常完成时显示 `Exited (0)`。后续请在 `/opt/gocloudstorage` 运行 Compose 命令，保留两个配置文件和 `.env`。

4. 脚本会检查 HTTPS。Caddy 使用 [ACME shortlived](https://caddyserver.com/docs/caddyfile/directives/tls) 自动申请和续订 [Let's Encrypt IP 证书](https://letsencrypt.org/2026/01/15/6day-and-ip-general-availability/)。看到成功提示后，从电脑打开脚本输出的 `https://公网IPv4/`，注册新账号，上传并下载一个小文件，再测试大于 5 MiB 的分片上传。首页检查不会验证存储权限。

## 故障排查

```bash
cd /opt/gocloudstorage
sudo docker compose ps
sudo docker compose logs --tail=80 caddy app minio minio-init
df -h /var/lib/docker
```

- 如果证书未签发，确认公网 IP、80 和 443 入站规则以及 VM 的出站网络。不要忽略浏览器证书警告。
- 如果 IP 变化，编辑 `/opt/gocloudstorage/.env` 中的 `GCP_EXTERNAL_IP`，保留其他配置。执行 `sudo docker compose up -d --build --wait`。
- 重建容器会保留数据卷。磁盘损坏或删除会同时影响文件和数据库，请定期备份到其他磁盘。不要运行 `docker compose down -v`，它会删除文件和数据库卷。

## 可选的 GitHub Actions 自动部署

首次部署不依赖 GitHub。更新后的工作流只连接 GCP。若要使用自动部署，请在 GitHub 仓库的 **Settings → Environments → production** 添加以下 secrets。

| Secret | 内容 |
| --- | --- |
| `GCP_VM_HOST` | 与 `.env` 一致的外部 IPv4，不加协议或端口 |
| `GCP_VM_USER` | 在 VM 上运行安装脚本的 SSH 用户名 |
| `GCP_VM_SSH_PRIVATE_KEY` | 此用户的专用部署私钥，对应公钥须已在 VM 授权 |
| `GCP_VM_SSH_KNOWN_HOSTS` | 经核实的主机公钥行，可在可信的网页 SSH 中运行下面的命令获取 |

```bash
cd /opt/gocloudstorage
printf '%s ' "$(sed -n 's/^GCP_EXTERNAL_IP=//p' .env)"
cat /etc/ssh/ssh_host_ed25519_key.pub
```

拉取请求会运行 Go 静态检查、竞态测试、浏览器模块语法检查和 Docker 镜像构建。推送到 main 或在 main 上手动运行 **Actions → Deploy to GCP VM** 时，所有检查通过后才会部署。

确认 Actions 运行器有 SSH 访问权限，且部署用户可以运行 Docker。工作流保留 .env，执行数据库迁移并核对线上页面。
