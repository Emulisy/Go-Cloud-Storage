#!/usr/bin/env bash
set -Eeuo pipefail

if [[ "${EUID}" -ne 0 ]]; then
  echo "Run this script as root: sudo bash deploy/setup-server.sh" >&2
  exit 1
fi

DEPLOY_USER="${SUDO_USER:-root}"
DEPLOY_GROUP="$(id -gn "${DEPLOY_USER}")"
APP_DIR="/opt/gocloudstorage"
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(dirname -- "${SCRIPT_DIR}")"

. /etc/os-release
case "$ID" in
  ubuntu|debian) ;;
  *) echo "Expected Ubuntu or Debian, found $ID" >&2; exit 1 ;;
esac

export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y ca-certificates curl openssl rsync

# Docker's official apt repository for this distribution.
install -m 0755 -d /etc/apt/keyrings
curl -fsSL "https://download.docker.com/linux/$ID/gpg" -o /etc/apt/keyrings/docker.asc
chmod a+r /etc/apt/keyrings/docker.asc
cat > /etc/apt/sources.list.d/docker.sources <<EOF
Types: deb
URIs: https://download.docker.com/linux/$ID
Suites: ${UBUNTU_CODENAME:-$VERSION_CODENAME}
Components: stable
Architectures: $(dpkg --print-architecture)
Signed-By: /etc/apt/keyrings/docker.asc
EOF

apt-get update
apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
systemctl enable --now docker

if [[ "${DEPLOY_USER}" != "root" ]]; then
  usermod -aG docker "${DEPLOY_USER}"
fi

install -d -m 0755 -o "${DEPLOY_USER}" -g "${DEPLOY_GROUP}" "${APP_DIR}"
rsync -a --delete \
  --exclude '.git/' \
  --exclude '.env' \
  --chown="${DEPLOY_USER}:${DEPLOY_GROUP}" \
  "${PROJECT_DIR}/" "${APP_DIR}/"

if [[ ! -e "${APP_DIR}/.env" ]]; then
  install -m 0600 -o "${DEPLOY_USER}" -g "${DEPLOY_GROUP}" /dev/null "${APP_DIR}/.env"
fi

echo
echo "Server setup complete."
echo "Application directory: ${APP_DIR}"
if [[ "${DEPLOY_USER}" != "root" ]]; then
  echo "Log out and back in first so the Docker group membership takes effect."
fi
