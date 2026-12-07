// Package faults is the set of switches that break bank-sim on purpose for tests. A field's zero value is off.
package faults

import "errors"

// MaxSlowMS bounds slow_ms so one switch cannot park every request for minutes.
const MaxSlowMS = 60000

// Faults is the whole set, replaced as one by PUT /v1/faults.
type Faults struct {
	// SlowMS is how long every reply from the other routes waits first.
	SlowMS int32 `json:"slow_ms"`
	// DuplicateWebhook sends every webhook delivery twice.
	DuplicateWebhook bool `json:"duplicate_webhook"`
	// DebitFailures is how many of the next debits answer 503 and record nothing.
	DebitFailures int32 `json:"debit_failures"`
}

// Validate refuses values outside the contract's ranges.
func (f Faults) Validate() error {
	if f.SlowMS < 0 || f.SlowMS > MaxSlowMS {
		return errors.New("slow_ms must be between 0 and 60000")
	}
	if f.DebitFailures < 0 {
		return errors.New("debit_failures must not be negative")
	}
	return nil
}
