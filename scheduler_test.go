package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTickSafeAndEngineLog(t *testing.T) {
	dir := t.TempDir()
	st, err := newStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := &engine{store: st, toss: &tossClient{store: st}}
	// 설정이 없으면 틱은 키 없음으로 끝나고 패닉 없이 결과를 반환해야 합니다.
	if res := eng.tickSafe("test"); res == "" {
		t.Fatal("tickSafe returned empty result")
	}
	st.engineLog("테스트 시작 로그")
	data, err := os.ReadFile(filepath.Join(dir, "engine.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "테스트 시작 로그") {
		t.Fatalf("engine.log missing line: %s", data)
	}
}
