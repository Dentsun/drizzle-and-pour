package networksimtest

import (
	"context"
	"sync"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

// Issuer is a fake card-auth: an ISO 8583 server that records every message and answers with Handle, which defaults to
// approving a 0100 with approval code APPR01 and answering a 0400 with 00.
type Issuer struct {
	// Handle answers one request; nil means no reply, so the sender times out. Set it before the first send.
	Handle func(req *moov.Message) *moov.Message

	mu       sync.Mutex
	received []string // MTI and STAN of each message, in arrival order
	msgs     []*moov.Message
	srv      *iso8583.Server // nil while stopped
	addr     string
}

// StartIssuer starts the server and closes it with the test.
func StartIssuer(t *testing.T) *Issuer {
	t.Helper()
	i := &Issuer{}
	i.Handle = i.approve
	i.start(t, "127.0.0.1:0")
	t.Cleanup(i.Stop)
	return i
}

func (i *Issuer) start(t *testing.T, addr string) {
	t.Helper()
	srv := iso8583.NewServer(i.handle, func(err error) { t.Logf("fake issuer: %v", err) })
	if err := srv.Start(addr); err != nil {
		t.Fatal(err)
	}
	i.mu.Lock()
	i.srv, i.addr = srv, srv.Addr()
	i.mu.Unlock()
}

// Addr is the address the issuer listens on, and listens on again after Restart.
func (i *Issuer) Addr() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.addr
}

// Stop closes the server and every connection to it, as a crashed card-auth would. It is safe to call twice.
func (i *Issuer) Stop() {
	i.mu.Lock()
	srv := i.srv
	i.srv = nil
	i.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
}

// Restart starts the server again on the address it had, retrying while the old listener releases the port. What it
// received before is kept.
func (i *Issuer) Restart(t *testing.T) {
	t.Helper()
	i.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv := iso8583.NewServer(i.handle, func(err error) { t.Logf("fake issuer: %v", err) })
		err := srv.Start(i.Addr())
		if err == nil {
			i.mu.Lock()
			i.srv = srv
			i.mu.Unlock()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("restart on %s: %v", i.Addr(), err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Dial opens a client to the issuer, closed with the test.
func (i *Issuer) Dial(t *testing.T) *iso8583.Client {
	t.Helper()
	c, err := iso8583.Dial(context.Background(), i.Addr(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (i *Issuer) handle(req *moov.Message) *moov.Message {
	mti, _ := req.GetMTI()
	stan, _ := req.GetString(11)
	i.mu.Lock()
	i.received = append(i.received, mti+" "+stan)
	i.msgs = append(i.msgs, req)
	handle := i.Handle
	i.mu.Unlock()
	if handle == nil {
		return nil
	}
	return handle(req)
}

func (i *Issuer) approve(req *moov.Message) *moov.Message {
	reply, err := iso8583.NewReply(req, "00")
	if err != nil {
		panic(err)
	}
	if mti, _ := req.GetMTI(); mti == "0100" {
		if err := reply.Field(38, "APPR01"); err != nil {
			panic(err)
		}
	}
	return reply
}

// Decline answers every 0100 with code and a 0400 with 00.
func Decline(code string) func(*moov.Message) *moov.Message {
	return func(req *moov.Message) *moov.Message {
		reply, err := iso8583.NewReply(req, code)
		if mti, _ := req.GetMTI(); mti == "0400" {
			err = reply.Field(39, "00")
		}
		if err != nil {
			panic(err)
		}
		return reply
	}
}

// Received lists the messages that arrived as "MTI STAN", in order.
func (i *Issuer) Received() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.received...)
}

// Messages returns the messages that arrived, in order.
func (i *Issuer) Messages() []*moov.Message {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]*moov.Message(nil), i.msgs...)
}
