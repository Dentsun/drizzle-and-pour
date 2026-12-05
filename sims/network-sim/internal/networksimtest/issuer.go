package networksimtest

import (
	"context"
	"sync"
	"testing"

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
	srv      *iso8583.Server
}

// StartIssuer starts the server and closes it with the test.
func StartIssuer(t *testing.T) *Issuer {
	t.Helper()
	i := &Issuer{}
	i.Handle = i.approve
	i.srv = iso8583.NewServer(i.handle, func(err error) { t.Logf("fake issuer: %v", err) })
	if err := i.srv.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(i.srv.Close)
	return i
}

// Dial opens a client to the issuer, closed with the test.
func (i *Issuer) Dial(t *testing.T) *iso8583.Client {
	t.Helper()
	c, err := iso8583.Dial(context.Background(), i.srv.Addr(), nil)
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
