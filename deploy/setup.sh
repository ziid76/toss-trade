#!/usr/bin/env bash
# 토스 프록시+엔진 Go 서버 설치 스크립트 (Amazon Linux 2023 / Ubuntu 24.04 공용)
# 사용법: sudo bash setup.sh 내도메인.example.com
#   - 이 스크립트가 있는 폴더의 상위 폴더(소스 루트)에서 실행하거나, zip을 푼 폴더에서 실행하세요.
set -euo pipefail

DOMAIN="${1:-}"
if [ -z "$DOMAIN" ]; then
  echo "사용법: sudo bash setup.sh 내도메인.example.com"
  exit 1
fi
if [ "$(id -u)" -ne 0 ]; then
  echo "root 권한이 필요합니다: sudo bash setup.sh $DOMAIN"
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
SRC_DIR="$(dirname "$SCRIPT_DIR")"
INSTALL_DIR=/opt/toss-aws-server
DATA_DIR=/var/lib/toss-aws-server

# 패키지 매니저 판별
if command -v dnf >/dev/null 2>&1; then
  PKG=dnf
elif command -v apt-get >/dev/null 2>&1; then
  PKG=apt
else
  echo "dnf/apt를 찾지 못했습니다. Amazon Linux 2023 또는 Ubuntu에서 실행하세요."
  exit 1
fi

echo "== 1. 전용 사용자/폴더 준비 =="
if ! id toss >/dev/null 2>&1; then
  useradd --system --home "$DATA_DIR" --shell /usr/sbin/nologin toss 2>/dev/null \
    || useradd --system --home "$DATA_DIR" --shell /sbin/nologin toss
fi
mkdir -p "$INSTALL_DIR" "$DATA_DIR"
chown toss:toss "$DATA_DIR"
chmod 700 "$DATA_DIR"

echo "== 2. Go 바이너리 배치 (없으면 소스 빌드) =="
if [ -x "$SRC_DIR/toss-server" ]; then
  install -m 755 "$SRC_DIR/toss-server" "$INSTALL_DIR/toss-server"
elif command -v go >/dev/null 2>&1; then
  (cd "$SRC_DIR" && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$INSTALL_DIR/toss-server" .)
else
  echo "Go가 없어 설치합니다."
  if [ "$PKG" = dnf ]; then
    dnf install -y golang
  else
    apt-get update && apt-get install -y golang-go
  fi
  (cd "$SRC_DIR" && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$INSTALL_DIR/toss-server" .)
fi
chmod 755 "$INSTALL_DIR/toss-server"

echo "== 3. systemd 등록 =="
install -m 644 "$SCRIPT_DIR/toss-aws-server.service" /etc/systemd/system/toss-aws-server.service
systemctl daemon-reload
systemctl enable --now toss-aws-server
sleep 1
systemctl --no-pager --lines=5 status toss-aws-server || true

echo "== 후보 관측 서비스 설치 =="
bash "$SCRIPT_DIR/install-universe-shadow.sh"

echo "== 4. Caddy 설치 (HTTPS 자동 발급) =="
if ! command -v caddy >/dev/null 2>&1; then
  if [ "$PKG" = apt ]; then
    apt-get install -y debian-keyring debian-archive-keyring apt-transport-https curl gnupg
    curl -1sLf 'https://dl.cloudsmith.io/public/caddy/stable/gpg.key' \
      | gpg --dearmor -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg
    curl -1sLf 'https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt' \
      | tee /etc/apt/sources.list.d/caddy-stable.list >/dev/null
    apt-get update && apt-get install -y caddy
  else
    # Amazon Linux 2023: 공식 정적 바이너리 설치
    ARCH="$(uname -m)"
    case "$ARCH" in
      x86_64) CADDY_ARCH=amd64 ;;
      aarch64) CADDY_ARCH=arm64 ;;
      *) echo "지원하지 않는 아키텍처: $ARCH"; exit 1 ;;
    esac
    curl -fsSL "https://caddyserver.com/api/download?os=linux&arch=${CADDY_ARCH}" -o /usr/local/bin/caddy
    chmod 755 /usr/local/bin/caddy
    if ! id caddy >/dev/null 2>&1; then
      useradd --system --home /var/lib/caddy --shell /usr/sbin/nologin caddy 2>/dev/null \
        || useradd --system --home /var/lib/caddy --shell /sbin/nologin caddy
    fi
    mkdir -p /var/lib/caddy /etc/caddy
    chown caddy:caddy /var/lib/caddy
    cat > /etc/systemd/system/caddy.service <<'UNIT'
[Unit]
Description=Caddy
After=network-online.target
Wants=network-online.target

[Service]
Type=notify
User=caddy
Group=caddy
ExecStart=/usr/local/bin/caddy run --environ --config /etc/caddy/Caddyfile
ExecReload=/usr/local/bin/caddy reload --config /etc/caddy/Caddyfile --force
AmbientCapabilities=CAP_NET_BIND_SERVICE
Restart=on-failure
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
UNIT
  fi
fi

echo "== 5. Caddyfile 작성 ($DOMAIN) =="
mkdir -p /etc/caddy
cat > /etc/caddy/Caddyfile <<EOF
$DOMAIN {
	reverse_proxy 127.0.0.1:8080
}
EOF
systemctl daemon-reload
systemctl enable caddy
systemctl restart caddy
sleep 1
systemctl --no-pager --lines=5 status caddy || true

PUBLIC_IP="$(curl -fsSL https://api.ipify.org || echo '확인 실패')"
cat <<EOF

== 설치 완료 ==
- 관리 화면: https://$DOMAIN/toss-proxy/admin.php
  (처음 접속하면 관리자 비밀번호를 설정합니다. 도메인 DNS 전파와 인증서 발급에 1~2분 걸릴 수 있습니다.)
- 이 서버 공인 IP: $PUBLIC_IP
  토스증권 WTS의 Open API 허용 IP에 이 IP(Elastic IP)를 등록하세요.

== AWS 보안 그룹 안내 (콘솔에서 직접 설정) ==
- 443/tcp: 104.29.0.0/16, 87.81.0.0/16 (공간 서버 대역) + 본인 IP만 허용
- 80/tcp: 인증서 발급/갱신용. 발급이 끝나면 본인 IP만으로 좁혀도 되지만,
  갱신 때 다시 필요하므로 0.0.0.0/0 허용을 유지하는 편이 안전합니다.
- 22/tcp (SSH): 본인 IP만 허용
- 8080은 외부에 열지 마세요. Go 서버는 localhost에서만 듣습니다.

== 다음 순서 ==
1. 관리 화면에서 비밀번호 설정 -> 토스 키 등록 -> 연결 테스트
2. 공간 연결 화면의 프록시 주소를 https://$DOMAIN/toss-proxy 로 바꾸고
   관리 화면의 프록시 토큰을 입력
3. 자동매매는 모의 모드로 먼저 켜서 하루 이상 확인한 뒤 실거래로 전환
EOF
