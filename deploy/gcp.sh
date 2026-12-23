#!/usr/bin/env bash
# Run as the SSH user on a fresh Compute Engine VM.
set -Eeuo pipefail
cd "$(dirname "$0")/.."
app_dir=/opt/gocloudstorage
if [[ -s "$app_dir/.env" ]] && ! grep -qxF 'COMPOSE_FILE=compose.yaml:compose.gcp.yaml' "$app_dir/.env"; then
  echo "Another installation already exists in $app_dir. Stopping." >&2
  exit 1
fi

sudo bash deploy/setup-server.sh
cd "$app_dir"
ip=$(curl -fsS --noproxy '*' --max-time 5 -H 'Metadata-Flavor: Google' \
  http://metadata.google.internal/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip) || {
  echo 'No external IPv4 on the first network interface. Check Compute Engine networking.' >&2
  exit 1
}
[[ "$ip" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || exit 1

if [[ ! -s .env ]]; then
  echo "Site: https://$ip"
  umask 077
  tmp=$(mktemp .env.XXXXXXXX)
  trap 'rm -f "$tmp"' EXIT
  root_password=$(openssl rand -hex 32)
  app_password=$(openssl rand -hex 32)
  jwt_secret=$(openssl rand -hex 32)
  minio_admin=$(openssl rand -hex 10)
  minio_admin_password=$(openssl rand -hex 24)
  minio_user=$(openssl rand -hex 10)
  minio_password=$(openssl rand -hex 24)
  cat > "$tmp" <<EOF
COMPOSE_FILE=compose.yaml:compose.gcp.yaml
CADDY_CONFIG_DIR=./deploy/gcp
GCP_EXTERNAL_IP=$ip
MYSQL_ROOT_PASSWORD=$root_password
MYSQL_DATABASE=gocloudstorage
MYSQL_USER=gocloudstorage
MYSQL_PASSWORD=$app_password
JWT_SECRET=$jwt_secret
MINIO_ROOT_USER=$minio_admin
MINIO_ROOT_PASSWORD=$minio_admin_password
MINIO_ACCESS_KEY_ID=$minio_user
MINIO_SECRET_ACCESS_KEY=$minio_password
WEBDAV_ENABLED=true
EOF
  mv "$tmp" .env
  trap - EXIT
elif ! grep -qxF "GCP_EXTERNAL_IP=$ip" .env; then
  echo "External IP changed. Check GCP_EXTERNAL_IP in $app_dir/.env before deploying." >&2
  exit 1
fi

# The current SSH session may not have picked up its new Docker group yet.
sudo docker compose config --quiet
sudo docker compose run --rm --no-deps -T caddy \
  caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
sudo docker compose up -d --build --wait --wait-timeout 180
echo "Waiting for the TLS certificate for https://$ip ..."
# Avoid relying on NAT hairpinning to the VM's own public IP.
curl --fail --silent --show-error --retry 15 --retry-all-errors --retry-delay 5 \
  --max-time 10 --connect-to "$ip:443:127.0.0.1:443" "https://$ip/" -o /dev/null || {
  echo "Check inbound TCP 80/443 and run: cd $app_dir && sudo docker compose logs --tail=80 caddy" >&2
  exit 1
}
echo "Open https://$ip/ and test a new account, upload and download."
