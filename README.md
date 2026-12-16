# 토스 프록시 + 자동매매 엔진 (Go, AWS용)

NAS PHP 패키지를 Go 단일 바이너리로 재작성한 버전입니다.
표준 라이브러리만 사용하므로 외부 모듈 다운로드 없이 빌드됩니다.
경로와 동작은 확장자 없는 경로(`/toss-proxy/proxy`, `candidates`, `state`, `decision`, `admin`, `today`)와
기존 `.php` 호환 경로(`/toss-proxy/proxy.php` 등)를 모두 지원합니다. 엔진은 프로세스 안에서 1분마다
자동 실행되므로 별도 cron/스케줄러 등록이 필요 없습니다.

구성: `인터넷 → Caddy(HTTPS 종료) → Go 서버(localhost:8080) → 토스 API`
토스 키는 이 서버의 데이터 폴더(`/var/lib/toss-aws-server`, 권한 600 파일)에만 저장됩니다.

## 신규 진입 지수 필터

후보 전송 시 종목마다 `{"symbol":"005930","market":"KOSPI"}`처럼 시장을 지정하세요. `KOSDAQ`과 한글 시장명도 허용합니다. 시장 정보가 없으면 기존 호환을 위해 086520, 058470, 125490, 277810은 KOSDAQ, 나머지는 KOSPI로 추정합니다. 관리자 화면에서 기본값 표시를 확인하세요.

신호 생성 전과 승인 후에 해당 시장의 지수를 조회합니다. 전일 대비 −2% 이하이고 저점 대비 회복 폭이 0.3%p 미만이면 해당 종목을 10분간 보류합니다. 회복 폭은 (현재 지수 − 장중 저점) ÷ 전일 종가 × 100입니다. 통과 후에도 기존 진입 조건을 적용합니다. 청산에는 필터를 적용하지 않습니다.

지수 현재가 timestamp는 공식 스펙상 데이터 미제공 시 null일 수 있습니다. timestamp가 null이거나 10분 넘게 지연된 경우 신선한 1분봉 최신 종가(봉 시작 기준 5분 이내)로 대체하고, 대체도 불가능하면 신규 진입을 보류합니다. 오늘 일봉 저점이 아직 없으면 저점=현재가로 보수 계산(회복 폭 0)하며, 이전 거래일 종가를 확인할 수 없으면 보류합니다. 실패·대체 사유는 로그의 "지수 파싱" 줄과 보류 사유에 남습니다. 승인 후 재검증에 실패하면 해당 승인은 폐기합니다. 연속 실패로 필터를 해제하지 않습니다. 지수 요청에는 합산 10초 제한을 적용합니다.

`/toss-proxy/state`의 `pendingDecision`은 신호 시점의 `market`, `indexChangeRate`, `indexRecoveryPP`, `indexTrend15m`, `indexFetchedAt`을 제공합니다. 같은 거래일에 15분 간격의 분봉 종가가 없으면 추세는 null입니다. `indexQuotes`는 시장별 마지막 조회 기록이므로 `ok`와 `fetchedAt`을 확인하세요. `indexFailStreak`은 연속 실패 횟수입니다.

## GPT 비교 및 백업

배포 후 `/toss-proxy/admin`의 **GPT 비교 및 백업**에서 OpenAI API 키와 모델을 저장하고 연결 테스트를 실행하세요. 기본값은 꺼짐, 신규 설치 모델은 `gpt-6-luna`, 대기는 360초입니다. 테스트도 실제 과금 가능한 Responses API 요청입니다. 키 입력란을 비우면 기존 키를 유지하고 새 키를 입력하면 교체합니다. 삭제는 서버에 저장된 키를 지우고 기능을 끕니다. OpenAI에서의 키 폐기는 별도입니다.

### 장중 2단계 판단

신규 신호는 평일 09:10~14:30(KST)에만 만듭니다. 이미 발생한 신호는 14:30이 지나도 발생 후 20분 이내에 판단과 진입이 가능합니다. 예를 들어 14:29:02 신호는 14:49:02부터 만료됩니다. 주문 전에 가격·지수·위험 한도를 다시 확인하며 15:15 강제 청산 규칙은 그대로입니다.

관리자 화면에서 기계적 진입을 끄고 **2단계 판단 · Muse 필수**를 선택하세요. 장중 평가 모델과 추가 비교 모델(최대 2개), 최종 판단 모델을 지정할 수 있습니다. 최종 모델을 따로 고르지 않으면 장중 평가 모델을 사용합니다.

| 방식 | 신호 발생 시 | Muse 승인·거절 도착 시 | 무응답 시 |
|---|---|---|---|
| 2단계 판단 · Muse 필수 | GPT 1차 병렬 평가 | GPT 최종 검토 | 만료 |
| 2단계 판단 + 무응답 백업 (기존 both) | 백업 포함 1차 평가 | GPT 최종 검토 | 최소 360초 후 백업 |
| 1차 비교만 | GPT 1차 병렬 평가 | Muse 판단 반영 | 만료 |
| 백업만 | 대기 | Muse 판단 반영 | 설정 시간 후 백업 모델 호출 |
| 꺼짐 | GPT 호출 없음 | Muse 판단 반영 | 만료 |

Muse 외부 스케줄러는 5분마다 기존 /toss-proxy/state의 pendingDecision을 확인하고, 14:30 이후에도 만료 전까지 처리합니다. twoStage가 true이고 museReviewed가 false이면 해당 id를 decisionId로 사용하여 /toss-proxy/decision에 approve 또는 reject와 reason을 보냅니다. 같은 신호의 동일 응답은 중복 호출하지 않습니다. 이미 접수된 판단과 충돌하면 HTTP 409를 반환합니다. 최종 결과는 finalVerdict에서 확인합니다. 외부 스케줄은 별도로 설정합니다.

1차 평가와 Muse 응답 중 나중에 완료되는 쪽이 최종 검토를 시작합니다. 단계별 요청은 별도 과금되며 최종 요청은 신호 수치, 모델별 1차 판단·이유와 Muse 판단·이유를 포함합니다. reason에 키나 계좌정보를 넣지 마세요. Muse가 거절한 경우에도 비교용 최종 검토를 하되 진입을 차단합니다. 1차 평가 전체 실패, 최종 유보·오류·거절, 설정 변경, 만료 시에도 진입하지 않습니다.

2단계 모의투자는 Muse와 최종 모델이 모두 승인한 경우에만 재검증으로 진행합니다. 무응답 백업을 켜면 예외적으로 지정 백업 모델의 1차 판단을 반영합니다. 2단계 실거래와 실거래 백업에는 관리자 승인이 추가로 필요합니다. 판단 표는 체결 내역이 아니며 예상 금액은 신호가와 예상 수량의 곱입니다. 이전 기록에 없는 예상 수량은 표시하지 않습니다.

GPT에는 모멘텀(`momentum_pct`), 30분 평균가 대비 등락률(`vs_avg30_pct`), 지수 등락률(`index_pct`), 저점 회복 폭(`index_recovery_pp`), 확인 가능한 경우 15분 지수 변화율(`index_15m_pct`)을 전송합니다. 소수점 셋째 자리까지 반올림하며 주문 검증에는 원래 값을 사용합니다. 1차 평가에 종목코드, 절대 가격, 시각은 전송하지 않습니다. 관리 화면은 API가 사용량을 반환한 신호만 합산합니다. 추론 토큰은 출력에 포함되며 연결 테스트 사용량은 결과 메시지에만 표시합니다.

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
   신규 신호 09:10~14:30 평일, 오버나잇 금지, 후보 목록이 없거나 만료(4일 초과)되면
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
