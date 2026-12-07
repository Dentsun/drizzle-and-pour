package faults

import "testing"

func TestFaults_ValidateRefusesOutOfRange(t *testing.T) {
	for _, bad := range []Faults{{SlowMS: -1}, {SlowMS: MaxSlowMS + 1}, {DebitFailures: -1}} {
		if bad.Validate() == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
	for _, ok := range []Faults{{}, {SlowMS: MaxSlowMS, DuplicateWebhook: true, DebitFailures: 5}} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
}
