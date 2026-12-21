package main

// 운영 경보. 사람이 바로 알아야 하는 상황(청산 실패, 주문 상태 불명, 장 마감 후 잔여 포지션,
// 상태 파일 읽기 실패, 틱 오류 등)을 engine.log에 남기고, 설정된 경우 외부로 알립니다.
//
// 환경 변수(둘 다 선택, 없으면 로그만 남깁니다):
//   ALERT_WEBHOOK_URL                       JSON {"text": "...", "content": "..."}를 POST (Slack·Discord 호환)
//   TELEGRAM_BOT_TOKEN + TELEGRAM_CHAT_ID   텔레그램 봇 메시지
//
// 알림 본문에는 종목과 사유만 담고 키·토큰·계좌번호는 넣지 않습니다.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const alertRepeatSeconds = 600 // 같은 경보는 10분에 한 번만 외부로 보냅니다.

var (
	alertMu     sync.Mutex
	alertLast   = map[string]int64{}
	alertClient = &http.Client{Timeout: 10 * time.Second}
	// 테스트에서 가로챌 수 있도록 변수로 둡니다.
	alertSend = sendAlert
)

func (e *engine) alert(key, msg string) { e.store.alert(key, msg) }

// alert는 경보를 로그에 남기고 외부 알림을 보냅니다. key가 같으면 외부 알림만 10분간 묶습니다.
// 로그는 처음 한 번과 외부 알림을 다시 보낼 때만 남겨 매분 같은 줄이 쌓이지 않게 합니다.
func (s *store) alert(key, msg string) {
	now := time.Now().Unix()
	alertMu.Lock()
	k := s.dir + "|" + key
	recent := now-alertLast[k] < alertRepeatSeconds
	if !recent {
		alertLast[k] = now
	}
	alertMu.Unlock()
	if recent {
		return
	}
	s.engineLog("경고: " + msg)
	go alertSend("[토스 자동매매] " + msg)
}

func sendAlert(text string) {
	defer func() { recover() }()
	if hook := strings.TrimSpace(os.Getenv("ALERT_WEBHOOK_URL")); strings.HasPrefix(hook, "https://") {
		body, _ := json.Marshal(map[string]string{"text": text, "content": text})
		if resp, err := alertClient.Post(hook, "application/json", bytes.NewReader(body)); err == nil {
			resp.Body.Close()
		}
	}
	token, chat := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")), strings.TrimSpace(os.Getenv("TELEGRAM_CHAT_ID"))
	if token != "" && chat != "" {
		form := url.Values{"chat_id": {chat}, "text": {text}}
		if resp, err := alertClient.PostForm("https://api.telegram.org/bot"+url.PathEscape(token)+"/sendMessage", form); err == nil {
			resp.Body.Close()
		}
	}
}

// alertConfigured는 외부 알림 수단이 설정돼 있는지 알려 줍니다(관리 화면 표시용).
func alertConfigured() bool {
	return strings.HasPrefix(strings.TrimSpace(os.Getenv("ALERT_WEBHOOK_URL")), "https://") ||
		strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")) != "" && strings.TrimSpace(os.Getenv("TELEGRAM_CHAT_ID")) != ""
}
