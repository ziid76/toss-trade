package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPctString(t *testing.T) {
	cases := []struct {
		ratio float64
		want  string
	}{
		{0.0241, "+2.41%"},
		{0.0292, "+2.92%"},
		{-0.0145, "-1.45%"},
		{0, "+0.00%"},
	}
	for _, tc := range cases {
		if got := pctString(tc.ratio); got != tc.want {
			t.Errorf("pctString(%v) = %s, want %s", tc.ratio, got, tc.want)
		}
	}
	if got := pctValueString(1.727); got != "+1.73%" {
		t.Errorf("pctValueString(1.727) = %s", got)
	}
}

// 매도 판단 입력이 단위 붙은 퍼센트 문자열로 전송되는지 확인합니다.
// 리노공업 사례: 진입 53,900, 신호가 55,200이면 수익률은 +2.41%입니다.
func TestSellOpinionInputPctFormat(t *testing.T) {
	client := &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(req.Body)
		var body struct{ Input string }
		if json.Unmarshal(data, &body) != nil {
			t.Fatal("body")
		}
		if !strings.Contains(body.Input, `"return_pct":"+2.41%"`) {
			t.Errorf("return_pct 표기 오류: %s", body.Input)
		}
		if !strings.Contains(body.Input, `"from_high_pct":"-0.18%"`) {
			t.Errorf("from_high_pct 표기 오류: %s", body.Input)
		}
		value, _ := json.Marshal(opinion{"sell", "근거"})
		out, _ := json.Marshal(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": string(value)}}}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(out)))}, nil
	})}
	got, _ := requestSellOpinion(client, gptSettings{Key: "k", Model: "test"},
		PendingSell{Price: 55200, EntryPrice: 53900, HighPrice: 55300, Reason: "장 마감 전 강제 청산"})
	if got.Verdict != "sell" {
		t.Fatal(got)
	}
}
