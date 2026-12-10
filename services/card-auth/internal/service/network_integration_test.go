//go:build integration

package service

import (
	"context"
	"strings"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

func networkMessage(de70, stan string) *moov.Message {
	m := moov.NewMessage(iso8583.Spec())
	m.MTI("0800")
	for de, v := range map[int]string{7: txTime, 11: stan, 70: de70} {
		if err := m.Field(de, v); err != nil {
			panic(err)
		}
	}
	return m
}

func TestSignOnAndEcho_Reply00(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	for _, de70 := range []string{"001", "301"} {
		reply := e.send(c, networkMessage(de70, stanOf(1)))
		got, _ := reply.GetString(70)
		if mti(reply) != "0810" || code(reply) != "00" || got != de70 {
			t.Errorf("DE70 %s: reply %s code %s DE70 %s, want 0810 00 echoing it", de70, mti(reply), code(reply), got)
		}
	}
	if e.rowCount() != 0 {
		t.Errorf("a network message left a row")
	}
}

func TestNetworkMessage_UnknownDE70_Code30(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	reply := e.send(e.client(), networkMessage("002", stanOf(1)))
	if mti(reply) != "0810" || code(reply) != "30" {
		t.Errorf("reply %s code %s, want 0810 30", mti(reply), code(reply))
	}
}

func TestServer_HandlerPanic_ConnectionSurvives(t *testing.T) {
	logs := captureLogs(t)
	e := newEnv(t, 1_000_000, roomyOptions())
	// A handler whose policy client is nil panics when it calls it: a programming error the server must survive.
	broken, err := New(e.db.AppPool(2), e.db.AppPool(2), clock.System(), nil, e.ledgerClient, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := iso8583.NewServer(broken.Handle, func(err error) { t.Logf("server: %v", err) })
	if err := srv.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	c, err := iso8583.Dial(context.Background(), srv.Addr(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	if _, err := trySend(c, tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}.msg(), 300*time.Millisecond); err != iso8583.ErrTimeout {
		t.Fatalf("send error %v, want a timeout: a panicking handler sends no reply", err)
	}
	if reply := e.send(c, networkMessage("301", stanOf(2))); code(reply) != "00" {
		t.Errorf("echo after the panic: code %s, want 00 on the same connection", code(reply))
	}
	if !strings.Contains(logs.String(), "handler panic") || strings.Contains(logs.String(), testPAN) {
		t.Errorf("the panic must be logged without the card number: %s", logs.String())
	}
}

func TestShutdown_DrainsInFlightBeforeClose(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	e.policy.SetDelay(200 * time.Millisecond)
	c := e.client()
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	replied := make(chan string, 1)
	go func() {
		r, err := trySend(c, p.msg(), 5*time.Second)
		got, _ := replyCodes(r, err)
		replied <- got
	}()
	eventually(t, "the authorization to reach policy", func() bool { return len(e.policy.AuthorizeRequests()) == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.h.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	if row := e.row(p.key()); row.Status != statusDone {
		t.Errorf("row status %s at the end of the drain, want done: the handler must finish first", row.Status)
	}
	if got := <-replied; got != "00" {
		t.Errorf("the message in flight got %q, want 00", got)
	}
	// Once draining, new messages get no reply.
	if _, err := trySend(c, tap{lifecycle: lc(2), stan: stanOf(2), amount: 450}.msg(), 300*time.Millisecond); err != iso8583.ErrTimeout {
		t.Errorf("a message after shutdown got %v, want a timeout", err)
	}
	if e.rowCount() != 1 {
		t.Errorf("a message after shutdown was claimed")
	}
}
