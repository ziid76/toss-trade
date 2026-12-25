#!/usr/bin/env bash
# Install a separate copy of the already deployed server. Only restart the observer.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
unit=toss-universe-shadow.service
bin=/opt/toss-aws-server
data=/var/lib/toss-aws-server/universe-shadow
root_run() {
    if (( EUID == 0 )); then "$@"; else sudo "$@"; fi
}

# Fail before replacing files if the binary or unit cannot run in read-only mode.
test -x "$bin/toss-server"
if ! "$bin/toss-server" -help 2>&1 | grep -E '^[[:space:]]+-universe-shadow([[:space:]]|$)' >/dev/null; then
    echo "수집기 실행 옵션이 없는 서버입니다. 최신 바이너리를 먼저 배포하세요." >&2
    exit 1
fi
test "$(grep '^ExecStart=' "$here/$unit")" = "ExecStart=$bin/universe-observer -universe-shadow"

root_run install -d -m 700 -o toss -g toss "$data"
if [[ -f "$bin/universe-observer" ]]; then
    root_run cp -p "$bin/universe-observer" "$bin/universe-observer.bak"
fi
root_run install -m 755 "$bin/toss-server" "$bin/universe-observer"
root_run install -m 644 "$here/$unit" "/etc/systemd/system/$unit"
root_run systemctl daemon-reload
root_run systemctl enable "$unit"
# enable --now alone would leave an already running process on the previous build.
root_run systemctl restart "$unit"
sleep 2
root_run systemctl is-enabled "$unit"
root_run systemctl is-active "$unit"
