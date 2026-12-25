package main

// 토스증권 Open API 프록시 + 자동매매 엔진 (Go 단일 바이너리).
// AWS EC2 t3.nano 같은 작은 서버에서 돌고, Caddy가 HTTPS를 종료해
// 이 서버(localhost:8080)로 넘깁니다. 경로는 PHP 버전과 동일합니다.

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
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
	shadow := flag.Bool("universe-shadow", false, "주문 없이 후보 40종목 비교 수집기만 실행")
	replay := flag.String("universe-replay", "", "저장된 후보 비교 자료로 보고서 재생성 (YYYY-MM-DD)")
	importLogs := flag.Bool("import-logs", false, "기존 engine.log에서 매수/매도 거래 이력을 trades.json으로 복구하고 종료합니다.")
	flag.Parse()
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "universe-replay" && *replay == "" {
			log.Fatal("재생 날짜가 필요합니다")
		}
	})

	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "./data"
	}
	st, err := newStore(dataDir)
	if err != nil {
		log.Fatalf("데이터 폴더를 만들지 못했습니다: %v", err)
	}
	krxFile = st.path("krx-calendar.json")
	reloadKRX()
	if *shadow || *replay != "" {
		if *importLogs || (*shadow && *replay != "") {
			log.Fatal("실행 모드는 하나만 지정하세요")
		}
		if err := runUniverse(st, *replay); err != nil {
			log.Fatal(err)
		}
		return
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
	if err := st.migrateLiveBE(); err != nil {
		log.Printf("본전 손절 관찰 설정 저장 실패 · 기존 설정 유지: %v", err)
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
	// 외부 LLM·분석 도구용 조회 API와 MCP (llm_api.go)
	mux.HandleFunc("/toss-proxy/api", srv.handleLLMAPI)
	mux.HandleFunc("/toss-proxy/api/", srv.handleLLMAPI)
	mux.HandleFunc("/toss-proxy/mcp", srv.handleMCP)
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
	// 종료 신호(systemctl restart 등)를 받으면 진행 중인 엔진 틱과 상태 저장이 끝난 뒤 종료합니다.
	// 주문 전송과 상태 저장 사이에 프로세스가 죽는 일을 줄이기 위한 것입니다.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-stop
		log.Printf("종료 신호(%v) 수신: 진행 중인 엔진 실행이 끝나기를 기다립니다.", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		server.Shutdown(ctx)
		cancel()
		eng.tickMu.Lock() // 실행 중인 틱이 끝날 때까지 대기. 이후 틱은 TryLock 실패로 건너뜁니다.
		st.mu.Lock()      // 재판단 스케줄러 등 다른 상태 쓰기가 끝날 때까지 대기
		st.engineLog("서버 종료: 종료 신호 " + sig.String())
		os.Exit(0)
	}()
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
	select {} // Shutdown 이후에는 위 고루틴이 틱 종료를 기다렸다가 프로세스를 끝냅니다.
}
