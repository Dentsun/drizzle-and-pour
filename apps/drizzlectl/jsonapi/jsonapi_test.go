package jsonapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCall_RefusalKeepsCodeAndMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Idempotency-Key") != "k1" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("headers %v", r.Header)
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad_request","message":"amount over the hold"}`))
	}))
	defer srv.Close()

	err := Call(context.Background(), srv.Client(), http.MethodPost, srv.URL+"/v1/refunds", "", "k1", map[string]int{"a": 1}, nil)
	var r *Refusal
	if !errors.As(err, &r) || r.Status != 400 || r.Code != "bad_request" || r.Message != "amount over the hold" {
		t.Fatalf("got %#v", err)
	}
	if want := "POST /v1/refunds: bad_request: amount over the hold (HTTP 400)"; err.Error() != want {
		t.Fatalf("got %q, want %q", err.Error(), want)
	}
}

func TestCallStatus_TellsACreateFromItsRepeat(t *testing.T) {
	created := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !created {
			created = true
			w.WriteHeader(http.StatusCreated)
		}
		_, _ = w.Write([]byte(`{"id":"tr-1"}`))
	}))
	defer srv.Close()

	for _, want := range []int{http.StatusCreated, http.StatusOK} {
		var out struct{ ID string }
		got, err := CallStatus(context.Background(), srv.Client(), http.MethodPost, srv.URL+"/v1/transfers", "", "k1", map[string]int{"a": 1}, &out)
		if err != nil || got != want || out.ID != "tr-1" {
			t.Fatalf("got %d, %v, %+v; want %d and tr-1", got, err, out, want)
		}
	}
}

func TestCall_GetSendsNoContentTypeAndDecodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "" || r.Header.Get("Authorization") != "Bearer jwt" {
			t.Errorf("headers %v", r.Header)
		}
		_, _ = w.Write([]byte(`{"n":7}`))
	}))
	defer srv.Close()

	var out struct{ N int }
	if err := Call(context.Background(), srv.Client(), http.MethodGet, srv.URL+"/x", "jwt", "", nil, &out); err != nil || out.N != 7 {
		t.Fatalf("got %v, %+v", err, out)
	}
}
