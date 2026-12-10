package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Payout is one merchant's payout for one business date, as network-sim's control API reports it for a payment.
type Payout struct {
	MerchantID    string    `json:"merchant_id"`
	BusinessDate  string    `json:"business_date"`
	Status        string    `json:"status"`
	Currency      string    `json:"currency"`
	PayoutMinor   int64     `json:"payout_minor"`
	PayoutAddress string    `json:"payout_address"`
	TxHash        string    `json:"tx_hash"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Network is the part of network-sim the ops view reads: the payouts of the days a payment cleared on (ADR 0128).
type Network interface {
	PayoutsOf(ctx context.Context, lifecycleID string) ([]Payout, error)
}

// networkSim reads network-sim's control API over HTTP. That API takes no merchant key, so the dashboard holds no
// secret for it; the hosted edge gates it, and the dashboard reaches it inside the network.
type networkSim struct {
	base string
	http *http.Client
}

const maxPayoutReply = 1 << 20

// NewNetworkSim returns the Network that reads base, an http(s) URL.
func NewNetworkSim(base string) (Network, error) {
	if u, err := url.Parse(base); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("ops: the network-sim URL %q is not an http(s) URL", base)
	}
	return &networkSim{base: strings.TrimRight(base, "/"), http: &http.Client{}}, nil
}

func (n *networkSim) PayoutsOf(ctx context.Context, lifecycleID string) ([]Payout, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.base+"/v1/payouts?lifecycle_id="+url.QueryEscape(lifecycleID), http.NoBody)
	if err != nil {
		return nil, err
	}
	res, err := n.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxPayoutReply))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("network-sim answered %d", res.StatusCode)
	}
	var out struct {
		Payouts []Payout `json:"payouts"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("network-sim's payouts: %w", err)
	}
	return out.Payouts, nil
}
