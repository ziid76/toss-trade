# 토스 프록시 + 자동매매 엔진 (Go, AWS용)

NAS PHP 패키지를 Go 단일 바이너리로 재작성한 버전입니다.
표준 라이브러리만 사용하므로 외부 모듈 다운로드 없이 빌드됩니다.
경로와 동작은 PHP 버전과 동일합니다(`/toss-proxy/proxy.php`, `candidates.php`,
`state.php`, `decision.php`, `admin.php`). 엔진은 프로세스 안에서 1분마다
자동 실행되므로 별도 cron/스케줄러 등록이 필요 없습니다.

구성: `인터넷 → Caddy(HTTPS 종료) → Go 서버(localhost:8080) → 토스 API`
토스 키는 이 서버의 데이터 폴더(`/var/lib/toss-aws-server`, 권한 600 파일)에만 저장됩니다.

## 1. AWS 인스턴스 만들기

1. AWS 콘솔에서 **서울 리전(ap-northeast-2)** 선택
2. EC2 → 인스턴스 시작
   - AMI: **Amazon Linux 2023** 또는 **Ubuntu Server 24.04 LTS**
   - 인스턴스 유형: **t3.nano** (메모리 0.5GB로 충분)
   - 키 페어: 새로 만들어 다운로드 (SSH 접속용, 잘 보관)
   - 스토리지: 기본 8GB면 충분
3. **Elastic IP** 할당 후 인스턴스에 연결 (고정 IP 확보가 핵심)
   - EC2 → 탄력적 IP → 주소 할당 → 작업 → 주소 연결

## 2. 보안 그룹 설정

인스턴스 보안 그룹 인바운드 규칙:

| 포트 | 허용 소스 | 용도 |
|---|---|---|
| 443 | `104.29.0.0/16`, `87.81.0.0/16`, 본인 IP/32 | 공간 서버 + 본인 접속 |
| 80 | `0.0.0.0/0` | Caddy 인증서 발급/갱신 |
| 22 | 본인 IP/32 | SSH |

8080은 열지 마세요. Go 서버는 localhost에서만 듣습니다.

## 3. 도메인 연결

보유 도메인 DNS에 A 레코드를 추가합니다.

```
toss.example.com  A  <Elastic IP>
```

## 4. 서버 설치

SSH로 접속한 뒤 이 패키지를 올리고 설치 스크립트를 실행합니다.

```bash
# 로컬 PC에서
scp -i 키페어.pem toss-aws-server.zip ec2-user@<Elastic IP>:~   # Ubuntu는 ubuntu@

# 서버에서
ssh -i 키페어.pem ec2-user@<Elastic IP>
unzip toss-aws-server.zip && cd toss-aws-server
sudo bash deploy/setup.sh toss.example.com
```

스크립트가 하는 일: 전용 사용자 생성, Go 바이너리 빌드/배치,
systemd 등록(`toss-aws-server`), Caddy 설치와 Caddyfile 작성, 서비스 시작.
Go가 없으면 패키지 매니저로 설치해 소스에서 빌드합니다(표준 라이브러리만 사용).

## 5. 토스 허용 IP 등록

토스증권 WTS → 설정 → Open API → 허용 IP에 **Elastic IP**를 등록합니다.
고정 IP라 한 번만 등록하면 됩니다. NAS 때 쓰던 집 IP 등록은 지워도 됩니다.

## 6. 초기 설정과 공간 연결

1. `https://toss.example.com/toss-proxy/admin.php` 접속
   - 처음 접속하면 관리자 비밀번호(10자 이상)를 설정합니다.
     **설치 직후 바로 설정하세요.** 첫 방문자가 비밀번호를 정할 수 있습니다.
   - 프록시 토큰이 함께 생성됩니다.
2. 관리 화면에서 토스 `client_id`/`client_secret` 등록 → 연결 테스트
3. 공간(대시보드) 연결 화면에서 프록시 주소를
   `https://toss.example.com/toss-proxy` 로 바꾸고 프록시 토큰 입력
   - NAS 주소로 저장돼 있던 값은 새 주소/토큰으로 교체해야 합니다.

## 7. 자동매매 활성화 순서 (모의 먼저)

1. 관리 화면에서 모드를 **모의**로 켜고 하루 이상 로그 확인
   (후보 수신 → 신호 → 판단 대기 → 승인/거절/타임아웃 → 가상 체결)
2. 이상이 없으면 실거래로 전환 (위험 확인 체크 필요)
3. 안전 규칙은 코드 고정: 총 투입 100만 원 하드캡, 한 종목, 하루 진입 최대 6회,
   하루 누적 실현손실 -3만 원 중단, 익절 +2%, 손절 -1.2%, 15:15 강제 청산,
   진입 09:10~14:30 평일, 오버나잇 금지, 후보 목록이 없거나 만료(4일 초과)되면
   진입하지 않음(고정 종목 폴백 없음), Muse 판단 대기 최대 20분

## 운영 메모

- 로그 확인: `sudo journalctl -u toss-aws-server -f`
  엔진 로그 파일: `/var/lib/toss-aws-server/engine.log`
- 데이터 파일: `/var/lib/toss-aws-server/` 아래 `config.json`(키 포함),
  `state.json`, `candidates.json`, `decision.json`, `token.json` (모두 권한 600)
- 업데이트: 새 바이너리로 교체 후 `sudo systemctl restart toss-aws-server`
  데이터 폴더는 그대로 두면 설정·상태가 유지됩니다.
- 백업: 데이터 폴더를 통째로 복사하면 됩니다. 키가 들어 있으니 보관에 주의하세요.
- 비용: t3.nano 온디맨드 월 4달러 안팎 + Elastic IP/디스크 포함 월 5~6달러 수준
