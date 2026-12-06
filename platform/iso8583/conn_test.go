package iso8583_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

func startServer(t *testing.T, h iso8583.Handler) *iso8583.Server {
	t.Helper()
	srv := iso8583.NewServer(h, func(err error) {
		if strings.Contains(err.Error(), testPAN) {
			t.Errorf("server error exposes the PAN: %v", err)
		}
	})
	if err := srv.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv
}

func approve(req *moov.Message) *moov.Message {
	reply, err := iso8583.NewReply(req, "00")
	if err != nil {
		return nil
	}
	return reply
}

func TestConn_ManyInFlightOnOneConnection(t *testing.T) {
	var mu sync.Mutex
	inFlight, peak := 0, 0
	srv := startServer(t, func(req *moov.Message) *moov.Message {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		return approve(req)
	})
	client, err := iso8583.Dial(context.Background(), srv.Addr(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = client.Close() }()

	const n = 50
	reqs := make([]*moov.Message, n)
	for i := range reqs {
		reqs[i] = buildRequest(t)
		if err := reqs[i].Field(11, fmt.Sprintf("%06d", i+1)); err != nil {
			t.Fatalf("set DE11: %v", err)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i, req := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stan := fmt.Sprintf("%06d", i+1)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reply, err := client.Send(ctx, req)
			if err != nil {
				errs <- fmt.Errorf("stan %s: %w", stan, err)
				return
			}
			if got, _ := reply.GetString(11); got != stan {
				errs <- fmt.Errorf("reply for %s carries DE11 %s", stan, got)
			}
			if code, _ := reply.GetString(39); code != "00" {
				errs <- fmt.Errorf("stan %s: DE39 = %q", stan, code)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if peak < 10 {
		t.Errorf("peak in-flight requests = %d; the connection is not multiplexing", peak)
	}
	t.Logf("%d requests, peak %d in flight on one connection", n, peak)
}

func TestConn_UnparseableMessageGetsFormatError_ConnectionSurvives(t *testing.T) {
	srv := startServer(t, approve)
	nc, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = nc.Close() }()

	bad := strings.Replace(goldenRequest, "2912", "29AB", 1) // DE14 is not digits; DE7 and DE11 parse first
	if err := iso8583.WriteFrame(nc, []byte(bad)); err != nil {
		t.Fatalf("write bad: %v", err)
	}
	reply := readReply(t, nc)
	if mti, _ := reply.GetMTI(); mti != "0110" {
		t.Errorf("reply MTI = %q, want 0110", mti)
	}
	if code, _ := reply.GetString(39); code != "30" {
		t.Errorf("DE39 = %q, want 30", code)
	}
	if stan, _ := reply.GetString(11); stan != "000123" {
		t.Errorf("DE11 = %q, want 000123 echoed", stan)
	}

	if err := iso8583.WriteFrame(nc, []byte(goldenRequest)); err != nil {
		t.Fatalf("write good: %v", err)
	}
	if code, _ := readReply(t, nc).GetString(39); code != "00" {
		t.Errorf("the connection did not survive: DE39 = %q, want 00", code)
	}
}

// TestConn_UnparseableRequestGetsFormatError_WhateverTheBadField covers fields moov
// reads without complaint but the profile refuses, which the reply must not echo.
func TestConn_UnparseableRequestGetsFormatError_WhateverTheBadField(t *testing.T) {
	reversal := moov.NewMessage(iso8583.Spec())
	reversal.MTI("0400")
	for de, v := range map[int]string{7: "1204153100", 11: "000124", 32: "00012345", 62: "00000000001234"} {
		if err := reversal.Field(de, v); err != nil {
			t.Fatalf("set DE%d: %v", de, err)
		}
	}
	reversalRaw, err := reversal.Pack() // moov's own Pack: Drizzle's would refuse the 14-digit DE62
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	cases := map[string]struct {
		raw       []byte
		wantMTI   string
		wantSTAN  string
		notEchoed int
	}{
		"0400 with a 14-digit lifecycle ID": {reversalRaw, "0410", "000124", 62},
		"0100 with letters in the PAN":      {[]byte(strings.Replace(goldenRequest, "16"+testPAN, "16ABCD"+testPAN[4:], 1)), "0110", "000123", 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := startServer(t, approve)
			nc, err := net.Dial("tcp", srv.Addr())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer func() { _ = nc.Close() }()
			if err := iso8583.WriteFrame(nc, tc.raw); err != nil {
				t.Fatalf("write: %v", err)
			}
			reply := readReply(t, nc)
			if mti, _ := reply.GetMTI(); mti != tc.wantMTI {
				t.Errorf("reply MTI = %q, want %q", mti, tc.wantMTI)
			}
			if code, _ := reply.GetString(39); code != "30" {
				t.Errorf("DE39 = %q, want 30", code)
			}
			if stan, _ := reply.GetString(11); stan != tc.wantSTAN {
				t.Errorf("DE11 = %q, want %q echoed", stan, tc.wantSTAN)
			}
			if reply.GetField(tc.notEchoed) != nil {
				t.Errorf("DE%d was echoed", tc.notEchoed)
			}
		})
	}
}

func TestConn_ReplyMTIFromAPeerIsNotPassedToTheHandler(t *testing.T) {
	called := make(chan struct{}, 1)
	srv := startServer(t, func(*moov.Message) *moov.Message {
		called <- struct{}{}
		return nil
	})
	nc, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = nc.Close() }()
	if err := iso8583.WriteFrame(nc, []byte(strings.Replace(goldenRequest, "0100", "0110", 1))); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case <-called:
		t.Error("the handler was called with a 0110")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestConn_GarbageFrameIsDroppedWithoutReply(t *testing.T) {
	srv := startServer(t, approve)
	nc, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = nc.Close() }()
	if err := iso8583.WriteFrame(nc, []byte("not an iso message")); err != nil {
		t.Fatalf("write garbage: %v", err)
	}
	if err := iso8583.WriteFrame(nc, []byte(goldenRequest)); err != nil {
		t.Fatalf("write good: %v", err)
	}
	if code, _ := readReply(t, nc).GetString(39); code != "00" {
		t.Errorf("DE39 = %q, want 00 as the first and only reply", code)
	}
}

func TestClient_SendTimesOutWhenNoReply(t *testing.T) {
	srv := startServer(t, func(*moov.Message) *moov.Message { return nil })
	client, err := iso8583.Dial(context.Background(), srv.Addr(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := client.Send(ctx, buildRequest(t)); !errors.Is(err, iso8583.ErrTimeout) {
		t.Errorf("err = %v, want ErrTimeout", err)
	}
}

func TestClient_SendWithExpiredContextWritesNothing(t *testing.T) {
	var calls atomic.Int32
	srv := startServer(t, func(req *moov.Message) *moov.Message { calls.Add(1); return approve(req) })
	client, err := iso8583.Dial(context.Background(), srv.Addr(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := client.Send(ctx, buildRequest(t)); !errors.Is(err, iso8583.ErrTimeout) {
		t.Errorf("err = %v, want ErrTimeout", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Errorf("the server saw %d messages, want 0", n)
	}
}

// TestClient_RepliesMatchedByClassAcquirerSTANAndTime sends four requests that
// differ in one part of the reply key each (class, DE32, DE7) and delays the 0100
// replies so the 0410 arrives first; dropping any part of the key mixes them up.
func TestClient_RepliesMatchedByClassAcquirerSTANAndTime(t *testing.T) {
	srv := startServer(t, func(req *moov.Message) *moov.Message {
		if mti, _ := req.GetMTI(); mti == "0100" {
			time.Sleep(200 * time.Millisecond)
		}
		return approve(req)
	})
	client, err := iso8583.Dial(context.Background(), srv.Addr(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = client.Close() }()

	build := func(mti string, de32, de7 string) *moov.Message {
		msg := buildRequest(t)
		if mti == "0400" {
			msg = moov.NewMessage(iso8583.Spec())
			for de, v := range profileMessages[2].fields {
				if err := msg.Field(de, v); err != nil {
					t.Fatalf("set DE%d: %v", de, err)
				}
			}
		}
		msg.MTI(mti)
		for de, v := range map[int]string{11: "000777", 32: de32, 7: de7} {
			if err := msg.Field(de, v); err != nil {
				t.Fatalf("set DE%d: %v", de, err)
			}
		}
		return msg
	}
	cases := []struct {
		name                       string
		req                        *moov.Message
		wantMTI, wantDE32, wantDE7 string
	}{
		{"0100", build("0100", "00000001", "1204160000"), "0110", "00000001", "1204160000"},
		{"0400 same key", build("0400", "00000001", "1204160000"), "0410", "00000001", "1204160000"},
		{"0100 other acquirer", build("0100", "00000002", "1204160000"), "0110", "00000002", "1204160000"},
		{"0100 other time", build("0100", "00000001", "1204160001"), "0110", "00000001", "1204160001"},
	}
	var wg sync.WaitGroup
	for _, tc := range cases {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reply, err := client.Send(ctx, tc.req)
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
				return
			}
			mti, _ := reply.GetMTI()
			de32, _ := reply.GetString(32)
			de7, _ := reply.GetString(7)
			if mti != tc.wantMTI || de32 != tc.wantDE32 || de7 != tc.wantDE7 {
				t.Errorf("%s: reply %s DE32 %s DE7 %s, want %s %s %s", tc.name, mti, de32, de7, tc.wantMTI, tc.wantDE32, tc.wantDE7)
			}
		}()
	}
	wg.Wait()
}

func TestClient_SendRefusesAMessageThePeerWouldReject(t *testing.T) {
	srv := startServer(t, approve)
	client, err := iso8583.Dial(context.Background(), srv.Addr(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = client.Close() }()
	bad := buildRequest(t)
	if err := bad.Field(14, "29AB"); err != nil {
		t.Fatalf("set DE14: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := client.Send(ctx, bad); err == nil || strings.Contains(err.Error(), testPAN) {
		t.Errorf("err = %v, want a pack error without the PAN", err)
	}
	reply, err := client.Send(ctx, buildRequest(t))
	if err != nil {
		t.Fatalf("the connection did not survive a refused message: %v", err)
	}
	if code, _ := reply.GetString(39); code != "00" {
		t.Errorf("DE39 = %q, want 00", code)
	}
}

func readReply(t *testing.T, nc net.Conn) *moov.Message {
	t.Helper()
	if err := nc.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("deadline: %v", err)
	}
	raw, err := iso8583.ReadFrame(nc)
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	msg, err := iso8583.Unpack(raw)
	if err != nil {
		t.Fatalf("unpack reply: %v", err)
	}
	return msg
}
