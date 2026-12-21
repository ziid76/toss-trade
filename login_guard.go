package main

// 관리자 로그인 시도 제한.
// 같은 접속지에서 15분 안에 5번 틀리면 1분간 잠그고, 이후 틀릴 때마다 잠금 시간을 두 배(최대 30분)로 늘립니다.
// 비밀번호 해시 계산(20만 회 반복)은 한 번에 하나만 실행해, 로그인 요청을 몰아 보내도
// 1분마다 도는 엔진 틱이 CPU를 뺏기지 않게 합니다.

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	loginFailWindow = 15 * time.Minute
	loginFreeTries  = 5
	loginMaxLock    = 30 * time.Minute
)

type loginRecord struct {
	fails       int
	first       time.Time
	lockedUntil time.Time
}

var (
	loginMu      sync.Mutex
	loginRecords = map[string]*loginRecord{}
	loginHashing = make(chan struct{}, 1)
)

// 접속지 식별. Caddy 뒤(루프백 접속)에서는 Caddy가 붙인 X-Forwarded-For의 마지막 값을 쓰고,
// 직접 노출된 경우에는 위조할 수 있는 헤더 대신 실제 접속 주소를 씁니다.
func loginClient(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if parts := strings.Split(r.Header.Get("X-Forwarded-For"), ","); len(parts) > 0 {
			if last := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(last) != nil {
				return last
			}
		}
	}
	return host
}

// checkLogin은 시도 제한을 적용해 비밀번호를 확인합니다. 잠겨 있으면 해시 계산 없이 실패합니다.
func (s *server) checkLogin(r *http.Request, password, hash string) bool {
	client := loginClient(r)
	now := time.Now()
	loginMu.Lock()
	rec := loginRecords[client]
	if rec != nil && now.Before(rec.lockedUntil) {
		loginMu.Unlock()
		return false
	}
	// 오래된 기록 정리(메모리 상한).
	if len(loginRecords) > 2000 {
		for k, v := range loginRecords {
			if now.Sub(v.first) > loginFailWindow && now.After(v.lockedUntil) {
				delete(loginRecords, k)
			}
		}
	}
	loginMu.Unlock()

	select {
	case loginHashing <- struct{}{}:
	case <-time.After(3 * time.Second):
		return false // 다른 로그인 확인이 밀려 있습니다. 대기열을 쌓지 않고 거절합니다.
	}
	ok := verifyPassword(password, hash)
	<-loginHashing

	loginMu.Lock()
	defer loginMu.Unlock()
	if ok {
		delete(loginRecords, client)
		return true
	}
	rec = loginRecords[client]
	if rec == nil || now.Sub(rec.first) > loginFailWindow && now.After(rec.lockedUntil) {
		rec = &loginRecord{first: now}
		loginRecords[client] = rec
	}
	rec.fails++
	if rec.fails >= loginFreeTries {
		lock := time.Minute << uint(min(rec.fails-loginFreeTries, 5))
		if lock > loginMaxLock {
			lock = loginMaxLock
		}
		rec.lockedUntil = now.Add(lock)
		s.store.engineLog(fmt.Sprintf("관리자 로그인 %d회 연속 실패: %s 접속지를 %d분간 잠급니다.", rec.fails, client, int(lock.Minutes())))
	} else {
		s.store.engineLog(fmt.Sprintf("관리자 로그인 실패(%d회): %s", rec.fails, client))
	}
	return false
}
