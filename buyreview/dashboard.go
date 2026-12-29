package buyreview

import (
	_ "embed"
	"encoding/json"
	"strings"
)

//go:embed panel.html
var panel string

// HTML returns a self-contained document for an authenticated dashboard iframe.
// Never pass unfiltered AI inputs, credentials or account numbers in reasons.
func HTML(rows []Pair, demo bool) (string, error) {
	if rows == nil {
		rows = []Pair{}
	}
	data, err := json.Marshal(struct {
		Rows []Pair
		Demo bool
	}{rows, demo})
	if err != nil {
		return "", err
	}
	return strings.Replace(panel, "/*DATA*/null", string(data), 1), nil
}
