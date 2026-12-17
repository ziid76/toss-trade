package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type creditReference struct {
	KeyHash          string
	At               int64
	Balance, DayCost float64
}

type costSummary struct {
	Month    float64  `json:"month"`
	Used     *float64 `json:"used,omitempty"`
	Estimate *float64 `json:"estimate,omitempty"`
	Since    string   `json:"since,omitempty"`
	Updated  string   `json:"updated"`
}

var costHTTP = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}
var invalidCosts = errors.New("비용 응답을 확인할 수 없습니다. 잠시 후 다시 조회하세요.")

// Costs are reported in UTC day buckets. Save the cost already reported on
// the calibration day so the estimate only subtracts subsequent charges.
func organizationCosts(ctx context.Context, client *http.Client, key string, start, end int64) (map[int64]float64, error) {
	totals := map[int64]float64{}
	params := url.Values{"start_time": {strconv.FormatInt(start, 10)}, "end_time": {strconv.FormatInt(end, 10)}, "bucket_width": {"1d"}, "limit": {"180"}}
	for page := 0; page < 8; page++ {
		req, err := http.NewRequestWithContext(ctx, "GET", "https://api.openai.com/v1/organization/costs?"+params.Encode(), nil)
		if err != nil {
			return nil, invalidCosts
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := client.Do(req)
		if err != nil {
			return nil, errors.New("OpenAI 비용 조회 연결 실패 또는 시간 초과")
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return nil, errors.New("조직 비용 조회 권한과 OpenAI 관리자 키를 확인하세요.")
		}
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("OpenAI 비용 조회 실패 (HTTP %d)", resp.StatusCode)
		}
		var result struct {
			Data []struct {
				Start   int64 `json:"start_time"`
				Results []struct {
					Amount struct {
						Value    *float64
						Currency string
					}
				}
			}
			More *bool  `json:"has_more"`
			Next string `json:"next_page"`
		}
		if err != nil || json.Unmarshal(raw, &result) != nil || result.Data == nil || result.More == nil {
			return nil, invalidCosts
		}
		for _, bucket := range result.Data {
			if bucket.Start < start || bucket.Start >= end || bucket.Results == nil {
				return nil, invalidCosts
			}
			for _, row := range bucket.Results {
				if row.Amount.Value == nil || !strings.EqualFold(row.Amount.Currency, "usd") {
					return nil, invalidCosts
				}
				totals[bucket.Start] += *row.Amount.Value
			}
		}
		if !*result.More {
			return totals, nil
		}
		if result.Next == "" || params.Get("page") == result.Next {
			return nil, invalidCosts
		}
		params.Set("page", result.Next)
	}
	return nil, invalidCosts
}

func (s *store) billing(ctx context.Context, client *http.Client, key string, now time.Time, balance *float64) (costSummary, error) {
	var ref creditReference
	var out costSummary
	now = now.UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Unix()
	today := now.Truncate(24 * time.Hour).Unix()
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	valid := balance == nil && readJSON(s.path("credit-reference.json"), &ref) && ref.KeyHash == hash && ref.At > 0 && ref.At <= now.Unix()
	day := today
	if valid {
		day = time.Unix(ref.At, 0).UTC().Truncate(24 * time.Hour).Unix()
	}
	amounts, err := organizationCosts(ctx, client, key, min(day, month), now.Unix())
	if err != nil {
		return out, err
	}
	if balance != nil {
		ref = creditReference{KeyHash: hash, At: now.Unix(), Balance: *balance, DayCost: amounts[today]}
		if writeJSONAtomic(s.path("credit-reference.json"), ref) != nil {
			return out, errors.New("기준 잔액 저장 실패")
		}
		valid = true
	}
	used := -ref.DayCost
	for at, v := range amounts {
		if at >= month {
			out.Month += v
		}
		if at >= day {
			used += v
		}
	}
	if valid {
		estimate := ref.Balance - used
		out.Estimate = &estimate
		out.Used = &used
		out.Since = clockQuant(ref.At)
	}
	out.Updated = clockQuant(now.Unix())
	return out, nil
}

func (s *server) handleBilling(w http.ResponseWriter, r *http.Request, token string) {
	if r.Method != "POST" || r.ParseForm() != nil || !s.validCSRF(r, token) {
		writeError(w, 403, "세션을 확인하고 새로고침하세요.")
		return
	}
	key := strings.TrimSpace(os.Getenv("OPENAI_ADMIN_KEY"))
	if key == "" {
		writeError(w, 503, "서버에 OPENAI_ADMIN_KEY를 설정하면 조직 사용액을 조회할 수 있습니다.")
		return
	}
	var balance *float64
	if r.PostForm.Has("balance") {
		v, err := strconv.ParseFloat(strings.TrimSpace(r.PostForm.Get("balance")), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 1e12 {
			writeError(w, 400, "기준 잔액을 USD로 입력하세요.")
			return
		}
		balance = &v
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	info, err := s.store.billing(ctx, costHTTP, key, time.Now(), balance)
	if err != nil {
		writeError(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, info)
}
