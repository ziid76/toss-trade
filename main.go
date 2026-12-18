package main

// 토스증권 Open API 프록시 + 자동매매 엔진 (Go 단일 바이너리).
// AWS EC2 t3.nano 같은 작은 서버에서 돌고, Caddy가 HTTPS를 종료해
// 이 서버(localhost:8080)로 넘깁니다. 경로는 PHP 버전과 동일합니다.

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	_ "time/tzdata" // 최소 이미지에서도 Asia/Seoul 시간대 사용
)

var kst *time.Location

func init() {
	var err error
	kst, err = time.LoadLocation("Asia/Seoul")
	if err != nil {
		kst = time.FixedZone("KST", 9*3600)
	}
}

func main() {
	importLogs := flag.Bool("import-logs", false, "기존 engine.log에서 매수/매도 거래 이력을 trades.json으로 복구하고 종료합니다.")
	flag.Parse()

	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "./data"
	}
	st, err := newStore(dataDir)
	if err != nil {
		log.Fatalf("데이터 폴더를 만들지 못했습니다: %v", err)
	}
	if *importLogs {
		added, updated, skipped, impErr := importTradesFromLog(st)
		if impErr != nil {
			log.Fatalf("로그 복구 실패: %v", impErr)
		}
		fmt.Printf("로그 거래 이력 복구 완료: 신규 %d건 추가, %d건 갱신, %d건 중복 건너뜀 (데이터 폴더: %s)\n",
			added, updated, skipped, dataDir)
		return
	}
	toss := &tossClient{store: st}
	eng := &engine{store: st, toss: toss}
	srv := &server{store: st, toss: toss, engine: eng}

	mux := http.NewServeMux()
	// 확장자 없는 경로와 기존 .php 호환 경로를 모두 지원합니다.
	for _, p := range []struct {
		path string
		fn   http.HandlerFunc
	}{
		{"/toss-proxy/proxy", srv.handleProxy},
		{"/toss-proxy/candidates", srv.handleCandidates},
		{"/toss-proxy/decision", srv.handleDecision},
		{"/toss-proxy/state", srv.handleState},
		{"/toss-proxy/engine", srv.handleEngineRun},
		{"/toss-proxy/admin", srv.handleAdmin},
		{"/toss-proxy/today", srv.handleToday},
		{"/toss-proxy/backtest", srv.handleBacktest},
	} {
		mux.HandleFunc(p.path, p.fn)
		mux.HandleFunc(p.path+".php", p.fn)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/toss-proxy/today", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	})

	// 내장 스케줄러: 1분마다 엔진 틱 (별도 cron 불필요)
	go eng.runScheduler()
	go eng.runRetryScheduler()

	bind := os.Getenv("BIND")
	if bind == "" {
		bind = "127.0.0.1"
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	addr := bind + ":" + port
	log.Printf("토스 프록시+엔진 서버 시작: http://%s (데이터 폴더 %s)", addr, dataDir)
	// engine.log에도 시작 기록을 남겨 재기동 여부를 로그 파일만으로 확인할 수 있게 합니다.
	st.engineLog(fmt.Sprintf("서버 시작: http://%s (데이터 폴더 %s)", addr, dataDir))
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}
