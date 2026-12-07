package transfer

import "testing"

func TestRecheck_Decisions(t *testing.T) {
	const need, head, nonce = 10, 100, 7
	final := func(hash string, succeeded, logOK bool) minedHash {
		return minedHash{Hash: hash, Block: 80, Succeeded: succeeded, LogOK: logOK}
	}
	young := minedHash{Hash: "0xyoung", Block: head - 2, Succeeded: true, LogOK: true}
	free := rechecked{Need: need, Head: head, Nonce: nonce, HeadNonce: nonce, ConfirmedNonce: nonce}
	with := func(change func(*rechecked)) rechecked {
		r := free
		change(&r)
		return r
	}
	for _, tc := range []struct {
		name string
		in   rechecked
		want resolution
		hash string
	}{
		{"an original hash with 3 confirmations", with(func(r *rechecked) { r.Original = []minedHash{young} }), resolveStillPending, ""},
		{"a pending cancel hash beats a final original", with(func(r *rechecked) {
			r.Original, r.Cancel, r.CancelExists = []minedHash{final("0xo", true, true)}, []minedHash{young}, true
		}), resolveStillPending, ""},
		{"an original final with the right log", with(func(r *rechecked) { r.Original = []minedHash{final("0xo", true, true)} }), resolveConfirm, "0xo"},
		{"an original final with another log", with(func(r *rechecked) { r.Original = []minedHash{final("0xo", true, false)} }), resolveBadReceipt, ""},
		{"an original final and reverted", with(func(r *rechecked) { r.Original = []minedHash{final("0xo", false, false)} }), resolveFail, "0xo"},
		{"a cancel final and succeeded", with(func(r *rechecked) {
			r.Cancel, r.CancelExists = []minedHash{final("0xc", true, false)}, true
		}), resolveCancelled, "0xc"},
		{"a cancel final and reverted", with(func(r *rechecked) {
			r.Cancel, r.CancelExists = []minedHash{final("0xc", false, false)}, true
		}), resolveCancelled, "0xc"},
		{"no receipt, nonce used at the confirmed height", with(func(r *rechecked) { r.HeadNonce, r.ConfirmedNonce = nonce+1, nonce+1 }), resolveNonceUsed, ""},
		{"no receipt, nonce used at the head only", with(func(r *rechecked) { r.HeadNonce = nonce + 1 }), resolveStillPending, ""},
		{"no receipt, nonce free, a cancel row exists", with(func(r *rechecked) { r.CancelExists = true }), resolveCancelUnverified, ""},
		{"no receipt, nonce free, no cancel row", free, resolveSendCancel, ""},
	} {
		got, m := decide(tc.in)
		if got != tc.want || m.Hash != tc.hash {
			t.Errorf("%s: decide = %s %q, want %s %q", tc.name, got, m.Hash, tc.want, tc.hash)
		}
	}
}
