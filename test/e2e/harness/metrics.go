package harness

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"
)

// NewestSample asks Prometheus for the raw samples of a selector over the last five minutes and returns the newest: its
// value and the time it was scraped. ok is false while Prometheus has none. A service's OTel metrics reach Prometheus
// through the Collector (the obs stack), so a sample's time says when it was scraped, not when the service measured it.
func (s *Stack) NewestSample(t testing.TB, selector string) (value string, at time.Time, ok bool) {
	t.Helper()
	body := callRaw(t, 30*time.Second, http.MethodGet, s.PrometheusURL+"/api/v1/query?query="+url.QueryEscape(selector+"[5m]"), "", "", nil, http.StatusOK, nil)
	value, at, ok, err := newestSample(body)
	if err != nil {
		t.Fatalf("prometheus %s: %v", selector, err)
	}
	return value, at, ok
}

// LedgerMetrics reads the ledger's own metrics text, ledger_invariant_ok among them.
func (s *Stack) LedgerMetrics(t testing.TB) string {
	t.Helper()
	return string(callRaw(t, 10*time.Second, http.MethodGet, s.LedgerMetricsURL, "", "", nil, http.StatusOK, nil))
}

func newestSample(body []byte) (value string, at time.Time, ok bool, err error) {
	var reply struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []struct {
				Values [][2]any `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return "", time.Time{}, false, err
	}
	if reply.Status != "success" {
		return "", time.Time{}, false, errors.New(reply.Error)
	}
	newest := math.Inf(-1)
	for _, series := range reply.Data.Result {
		for _, v := range series.Values {
			ts, tsOK := v[0].(float64)
			val, valOK := v[1].(string)
			if !tsOK || !valOK {
				return "", time.Time{}, false, errors.New("a sample is not [seconds, \"value\"]: " + strconv.Quote(string(body)))
			}
			if ts > newest {
				newest, value, ok = ts, val, true
			}
		}
	}
	if !ok {
		return "", time.Time{}, false, nil
	}
	return value, time.UnixMilli(int64(math.Round(newest * 1000))), true, nil
}
