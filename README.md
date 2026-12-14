# 토스 프록시 + 자동매매 엔진 (Go, AWS용)

NAS PHP 패키지를 Go 단일 바이너리로 재작성한 버전입니다.
표준 라이브러리만 사용하므로 외부 모듈 다운로드 없이 빌드됩니다.
경로와 동작은 확장자 없는 경로(`/toss-proxy/proxy`, `candidates`, `state`, `decision`, `admin`, `today`)와
기존 `.php` 호환 경로(`/toss-proxy/proxy.php` 등)를 모두 지원합니다. 엔진은 프로세스 안에서 1분마다
자동 실행되므로 별도 cron/스케줄러 등록이 필요 없습니다.

구성: `인터넷 → Caddy(HTTPS 종료) → Go 서버(localhost:8080) → 토스 API`
토스 키는 이 서버의 데이터 폴더(`/var/lib/toss-aws-server`, 권한 600 파일)에만 저장됩니다.

## GPT 비교 및 백업

배포 후 `/toss-proxy/admin`의 **GPT 비교 및 백업**에서 OpenAI API 키와 모델을 저장하고 연결 테스트를 실행하세요. 기본값은 꺼짐, 신규 설치 모델은 `gpt-6-luna`, 대기는 180초입니다. 테스트도 실제 과금 가능한 Responses API 요청입니다. 키 입력란을 비우면 기존 키를 유지하고 새 키를 입력하면 교체합니다. 삭제는 서버에 저장된 키를 지우고 기능을 끕니다. OpenAI에서의 키 폐기는 별도입니다.

장중 평가, Muse 무응답 백업, 연결 테스트에 각각 모델을 선택할 수 있습니다. 사전 목록은 `gpt-6-luna`, `gpt-6.1-terra`, `gpt-6.2-sol`입니다. 기존에 저장한 모델도 유지됩니다. 연결 테스트 모델은 해당 테스트에만 사용하며 자동매매 설정을 바꾸지 않습니다.

장중 평가에 추가 비교 모델을 최대 2개 선택할 수 있습니다. 비교 + 백업 모드는 백업 모델도 즉시 함께 요청합니다. 같은 모델을 여러 역할에 지정하면 한 번만 호출합니다. 모델마다 비용이 발생합니다. 백업만 켜면 대기 후 백업 모델만 요청합니다. 백업 모델이 실패해도 다른 모델의 판단을 주문에 사용하지 않습니다. 사전 목록의 세 모델은 낮은 추론 강도와 추론 포함 최대 1,024 출력 토큰을 사용합니다.

장중 시그널 비교 카드에서 신호를 펼치면 모델별 판단과 근거, 토큰 사용량을 볼 수 있습니다. 일치 건수는 Muse와 해당 모델이 모두 찬성 또는 거절한 경우만 비교합니다. 공동 판단 건수는 모델에 따라 다를 수 있으며 일치율은 수익률을 의미하지 않습니다.

자동매매 설정에서 기계적 진입을 끄고 모의투자부터 확인하세요. 전일 후보는 계속 Muse에서 받습니다. 유효한 후보가 없으면 신규 진입하지 않습니다.

| 방식 | GPT 요청 시점 | Muse 응답이 없을 때 |
|---|---|---|
| 꺼짐 | 없음 | 기존 대기 후 만료 |
| A/B 비교 | 신호 생성 직후 | GPT 의견은 기록만 함 |
| 백업 | 설정한 60~900초 경과 후 첫 유효 틱 | GPT 응답을 이후 틱에서 검토 |
| 비교 + 백업 | 신호 생성 직후 | 대기 시간 이후 기존 GPT 응답 사용 |

Muse 승인·거절을 우선합니다. GPT는 신호별로 모델마다 한 번씩 병렬 호출하며 20초 시간 초과, 응답 오류, 판단 유보 시 기존 Muse 대기를 유지합니다. 설정을 다시 저장하면 기존 GPT 결과는 백업에 사용하지 않습니다. 신호 만료(20분) 또는 모드 변경 시 진입하지 않습니다. GPT 요청 중 재시작하면 해당 요청은 재전송하지 않습니다.

모의투자 백업에서만 GPT 판단을 자동 반영합니다. 실거래 백업은 관리 화면을 새로고침해 GPT 의견과 예상 수량을 검토하세요. GPT 찬성 시 직접 승인하면 다음 유효 틱에서 Muse 응답과 가격 등을 다시 확인합니다. 관리자 거절은 대기 신호를 취소합니다. 기존 Muse 승인 경로는 그대로 유지됩니다.

GPT에는 모멘텀(`momentum_pct`)과 30분 평균가 대비 등락률(`vs_avg30_pct`) 두 수치만 백분율로 전송합니다. 소수점 셋째 자리까지 반올림하며 주문 검증에는 원래 값을 사용합니다. 종목코드, 절대 가격, 시각은 전송하지 않습니다. 관리 화면은 API가 사용량을 반환한 신호만 합산합니다. 추론 토큰은 출력에 포함되며 연결 테스트 사용량은 결과 메시지에만 표시합니다.

뉴스 검색은 하지 않습니다. 키는 데이터 폴더의 `gpt.json`에 평문으로 저장합니다(리눅스 권한 0600). 백업 파일 접근도 제한하세요. `gpt-reviews.json`에 최근 500건을 보관하며 관리 화면은 최근 10건과 양측 승인·거절 일치 건수를 표시합니다. 같은 신호를 두 시스템이 평가하며 주문은 한 경로에서만 실행합니다. 신호 15분 이상 17분 미만에 엔진이 조회한 첫 유효 가격의 변동률은 비용과 체결을 반영하지 않습니다. 시세가 없으면 공란에 해당하는 안내가 표시됩니다.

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
3. 안전 규칙은 코드 고정: 총 투입 2,000만 원 하드캡(전 포지션 합산), 동시 보유 최대 3종목, 하루 진입 최대 20회,
   하루 누적 실현손실 -3만 원 중단, 익절 +2%, 손절 -1.2%, 15:15 강제 청산,
   진입 09:10~14:30 평일, 오버나잇 금지, 후보 목록이 없거나 만료(4일 초과)되면
   진입하지 않음(고정 종목 폴백 없음), Muse 판단 대기 최대 20분

## 운영 메모

- 로그 확인: `sudo journalctl -u toss-aws-server -f`
  엔진 로그 파일: `/var/lib/toss-aws-server/engine.log`
- 데이터 파일: `/var/lib/toss-aws-server/` 아래 `config.json`(키 포함),
  `state.json`, `trades.json`, `candidates.json`, `decision.json`, `token.json` (모두 권한 600)
- 업데이트: 새 바이너리로 교체 후 `sudo systemctl restart toss-aws-server`
  데이터 폴더는 그대로 두면 설정·상태가 유지됩니다.
- 백업: 데이터 폴더를 통째로 복사하면 됩니다. 키가 들어 있으니 보관에 주의하세요.
- 비용: t3.nano 온디맨드 월 4달러 안팎 + Elastic IP/디스크 포함 월 5~6달러 수준

## 변경 사항: 다중 포지션 (2026-12-14)

기존에는 한 종목만 보유할 수 있어, 고가 종목 1주를 사면 남은 금액이 놀았습니다.
이제 동시 최대 3종목까지 보유할 수 있습니다.

- 총 투입 한도 2,000만 원 하드캡은 전 포지션 투입액(진입가×수량) 합산 기준입니다.
  추가 진입 수량은 잔여 한도(한도 - 보유 투입액 합계) 안에서만 계산하고,
  잔여 금액으로 1주도 못 사면 진입하지 않습니다.
- 같은 종목 중복 진입은 막습니다. 하루 최대 진입 20회, 하루 누적 실현손실
  -3만 원 중단, Muse 판단 대기 20분, 승인 후 가격 이탈 1.5% 취소 규칙은 그대로입니다.
- 익절 +2%/손절 -1.2%는 포지션별로 적용되고, 15:15 강제 청산·전일 포지션 청산·
  수동 강제 청산·Muse sell 명령은 전 포지션을 대상으로 합니다(한 틱에 한 종목씩 청산).
- 판단 대기(pendingDecision)는 한 번에 하나만 유지합니다.
- state.php 응답에 `positions` 배열(전체 보유 목록)과 `maxPositions`가 추가됐습니다.
  기존 `position` 필드는 호환을 위해 첫 번째 포지션을 그대로 담습니다.
- 구버전 상태 파일(`position` 필드만 있는 경우)은 읽을 때 자동으로 목록으로
  마이그레이션됩니다. 저장할 때도 `position`에 첫 포지션을 복사해 두어
  구버전 바이너리로 롤백해도 첫 포지션은 보입니다(나머지 포지션은 안 보이니 주의).

### 재배포 방법 (로컬 → GitHub → AWS `git pull`)

데이터 폴더(`/var/lib/toss-aws-server`)는 그대로 두면 설정·상태·후보·거래 이력이 유지됩니다.
장 마감 후나 포지션이 없을 때 교체하는 것을 권장합니다.

#### 1) 로컬 PC에서 변경 사항을 GitHub에 푸시

```bash
git status
git add .
git commit -m "업데이트 내용 요약"
git push origin main
```

#### 2) AWS 서버에서 `git pull` 후 빌드·재시작

서버에 저장소가 아직 없다면 최초 1회만 클론합니다:

```bash
git clone https://github.com/<계정>/<저장소>.git ~/toss-trade
```

이후 배포할 때마다 아래 순서로 실행합니다:

```bash
# 1. 최신 소스 받기
cd ~/toss-trade
git pull --ff-only origin main

# 2. 테스트 및 바이너리 빌드
go test ./...
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o toss-server .

# 3. 기존 바이너리 백업(선택) 및 새 바이너리 교체 후 서비스 재시작
sudo cp /opt/toss-aws-server/toss-server /opt/toss-aws-server/toss-server.bak
sudo install -m 755 toss-server /opt/toss-aws-server/toss-server
sudo systemctl restart toss-aws-server

# 4. 기동 로그 확인
sudo journalctl -u toss-aws-server -n 20 --no-pager
```

> **참고**: `git pull` 시 로컬 수정 충돌이 나면 `git status`로 확인 후 필요 시 `git reset --hard origin/main`으로 원격 기준에 맞춥니다.

#### 3) 배포 후 확인 및 롤백

- 브라우저에서 `/toss-proxy/today` (퀀트 대시보드) 및 `/toss-proxy/admin` (관리 화면)가 정상 동작하는지 확인합니다. (`.php` 확장자 경로도 호환 지원)
- 문제가 있으면 백업해 둔 바이너리로 즉시 되돌릴 수 있습니다:

```bash
sudo install -m 755 /opt/toss-aws-server/toss-server.bak /opt/toss-aws-server/toss-server
sudo systemctl restart toss-aws-server
```

### 과거 거래 로그(`engine.log`) → `trades.json` 1회성 복구

업데이트 이전의 매수·매도 내역이 `engine.log`에 남아 있다면, 아래 두 가지 방법 중 하나로 `trades.json`에 복구할 수 있습니다(중복 방지 처리가 되어 있어 여러 번 실행해도 안전합니다).

1. **관리 화면 버튼**: `/toss-proxy/admin` → **현재 상태 · 긴급 제어** 카드의 **`로그에서 거래이력 복구`** 버튼 클릭
2. **서버 CLI 명령**:
```bash
sudo -u toss DATA_DIR=/var/lib/toss-aws-server /opt/toss-aws-server/toss-server -import-logs
```
