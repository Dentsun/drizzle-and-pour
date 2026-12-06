package iso8583

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	moov "github.com/moov-io/iso8583"
	connection "github.com/moov-io/iso8583-connection"
	"github.com/moov-io/iso8583-connection/server"
)

// ErrTimeout is returned by Client.Send when no reply arrives in time.
var ErrTimeout = connection.ErrSendTimeout

// ErrClosed is returned by Client.Send after the connection has closed.
var ErrClosed = connection.ErrConnectionClosed

// Handler answers one request. It runs in its own goroutine per request, so many
// can be in flight on a connection. A nil return sends no reply.
type Handler func(req *moov.Message) *moov.Message

// requestID pairs a reply with its request: the message class (the second MTI
// digit, the same for 0100 and 0110) and the dedupe key DE32, DE11 and DE7.
// Two identical requests in flight at once share an ID, so send retransmissions
// only after the first has been answered or has timed out.
type requestID struct{}

func (requestID) GenerateRequestID(msg *moov.Message) (string, error) {
	mti, err := msg.GetMTI()
	if err != nil || len(mti) != 4 {
		return "", errors.New("message has no MTI")
	}
	stan, err := msg.GetString(11)
	if err != nil || stan == "" {
		return "", errors.New("message has no STAN")
	}
	acquirer, _ := msg.GetString(32)
	t, _ := msg.GetString(7)
	return mti[1:2] + "|" + acquirer + "|" + stan + "|" + t, nil
}

// reader frames and unpacks with this package's profile checks. A frame that does
// not parse is reported to reject and skipped, so one bad message does not close
// the connection; a framing error is fatal because the stream is out of step.
type reader struct {
	reject func(partial *moov.Message, err error)
}

func (r reader) ReadMessage(rd io.Reader) (*moov.Message, error) {
	raw, err := ReadFrame(rd)
	if err != nil {
		return nil, err
	}
	msg, err := Unpack(raw)
	if err != nil {
		partial := moov.NewMessage(Spec())
		_ = partial.Unpack(raw) // keeps the fields read before the failure
		r.reject(partial, err)
		return nil, nil
	}
	return msg, nil
}

type writer struct{}

func (writer) WriteMessage(w io.Writer, msg *moov.Message) error {
	packed, err := Pack(msg)
	if err != nil {
		return err
	}
	return WriteFrame(w, packed)
}

func connOptions(onError func(error), rd reader, inbound func(*connection.Connection, *moov.Message)) []connection.Option {
	return []connection.Option{func(o *connection.Options) error {
		o.MessageReader, o.MessageWriter = rd, writer{}
		o.RequestIDGenerator = requestID{}
		o.ErrorHandler = onError
		o.InboundMessageHandler = inbound
		return nil
	}}
}

// formatErrorReply answers a request that failed Unpack with response code 30. It
// echoes only the fields that would pass Pack on their own: the field that broke
// the request may be among those moov read, and echoing it would make the reply unsendable.
func formatErrorReply(partial *moov.Message) (*moov.Message, error) {
	mti, err := partial.GetMTI()
	if err != nil {
		return nil, plain(err)
	}
	rmti, ok := replyMTI[mti]
	if !ok {
		return nil, fmt.Errorf("no reply for MTI %q", mti)
	}
	newReply := func() *moov.Message {
		m := moov.NewMessage(Spec())
		m.MTI(rmti)
		_ = m.Field(39, "30")
		return m
	}
	reply := newReply()
	for _, de := range echoed {
		if partial.GetField(de) == nil {
			continue
		}
		v, err := partial.GetString(de)
		if err != nil || v == "" {
			continue
		}
		trial := newReply()
		if trial.Field(de, v) != nil {
			continue
		}
		if _, err := Pack(trial); err == nil {
			_ = reply.Field(de, v)
		}
	}
	return reply, nil
}

func orNoop(f func(error)) func(error) {
	if f == nil {
		return func(error) {}
	}
	return f
}

// Client is one long-lived connection to an issuer. It is safe for concurrent use,
// and any number of Sends can be in flight at once.
type Client struct{ c *connection.Connection }

// Dial connects to addr. ctx does not bound the dial: iso8583-connection v0.9.0
// dials with its fixed 10 second ConnectTimeout. onError, which may be nil,
// receives errors that cannot be returned to a caller, such as a reply nobody is
// waiting for.
func Dial(ctx context.Context, addr string, onError func(error)) (*Client, error) {
	onError = orNoop(onError)
	rd := reader{reject: func(_ *moov.Message, err error) { onError(err) }}
	c, err := connection.New(addr, Spec(), nil, nil, connOptions(onError, rd, nil)...)
	if err != nil {
		return nil, err
	}
	if err := c.ConnectCtx(ctx); err != nil {
		return nil, err
	}
	return &Client{c}, nil
}

// Send sends req and waits for its reply. Only ctx's deadline bounds the wait and
// gives ErrTimeout; cancelling ctx does not abort it, and without a deadline the
// library default of 30 seconds applies. Identical requests (same class, DE32,
// DE11 and DE7) in flight at once on one Client collide: the library keeps one
// waiter per ID, so send a retransmission only after the first Send has returned.
func (c *Client) Send(ctx context.Context, req *moov.Message) (*moov.Message, error) {
	var opts []connection.Option
	if dl, ok := ctx.Deadline(); ok {
		d := time.Until(dl)
		if d <= 0 {
			return nil, ErrTimeout
		}
		opts = append(opts, connection.SendTimeout(d))
	}
	return c.c.Send(req, opts...)
}

// Close waits for pending Sends, then closes the connection.
func (c *Client) Close() error { return c.c.Close() }

// Redialer is a Client that dials on first use and again after the connection drops, so an issuer restart does not
// need a restart of this side. It never resends: a Send that fails because the connection closed may or may not have
// reached the issuer, so it returns ErrClosed and leaves any retry, under the same message, to the caller; only the
// next Send uses the new connection. A dial that fails also returns ErrClosed. It is safe for concurrent use.
type Redialer struct {
	addr    string
	onError func(error)

	mu     sync.Mutex
	c      *Client
	closed bool
}

// NewRedialer returns a Redialer for addr. It does not connect until the first Send. onError may be nil.
func NewRedialer(addr string, onError func(error)) *Redialer {
	return &Redialer{addr: addr, onError: onError}
}

// client returns the live connection, dialling when there is none. Concurrent callers queue on the mutex: one that
// finds the dial done uses it, and after a failed dial each waiting caller dials in turn unless its ctx has ended.
func (r *Redialer) client(ctx context.Context) (*Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrClosed
	}
	if r.c != nil {
		select {
		case <-r.c.c.Done():
			r.c = nil
		default:
			return r.c, nil
		}
	}
	// Dial ignores ctx, so a caller that waited out its deadline on the mutex must not start another 10 s dial.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: dial %s: %w", ErrClosed, r.addr, err)
	}
	c, err := Dial(ctx, r.addr, r.onError)
	if err != nil {
		return nil, fmt.Errorf("%w: dial %s: %w", ErrClosed, r.addr, err)
	}
	r.c = c
	return c, nil
}

// Send sends req on the live connection, dialling first if the last one closed. See Client.Send for the timeout and for
// identical requests in flight.
func (r *Redialer) Send(ctx context.Context, req *moov.Message) (*moov.Message, error) {
	c, err := r.client(ctx)
	if err != nil {
		return nil, err
	}
	reply, err := c.Send(ctx, req)
	if errors.Is(err, ErrClosed) {
		// The library marks a connection closing before its Done channel closes, so client() could hand it out again.
		r.mu.Lock()
		if r.c == c {
			r.c = nil
		}
		r.mu.Unlock()
	}
	return reply, err
}

// Close closes the current connection and refuses later Sends. It takes the mutex a dial in progress holds, so it can
// wait for that dial, up to the library's 10 s connect timeout.
func (r *Redialer) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.c == nil {
		return nil
	}
	return r.c.Close()
}

// Server accepts connections and answers each request with a Handler. A frame that
// does not parse gets a reply with response code 30 when its MTI is a request
// type, and is dropped otherwise (ADR 0030).
//
// Close does not wait for handlers still running, so a handler that is mid-way
// when the server closes cannot reply; the caller must drain its handlers before
// Close and rely on its void loop for any hold left behind. Connections have no
// read idle timeout: a peer that sends a partial frame holds its goroutine until
// it disconnects.
type Server struct {
	s *server.Server
}

// NewServer builds a server. onError, which may be nil, receives errors that
// cannot be returned to a caller.
func NewServer(h Handler, onError func(error)) *Server {
	onError = orNoop(onError)
	s := server.New(Spec(), nil, nil)
	reply := func(c *connection.Connection, msg *moov.Message) {
		if msg == nil {
			return
		}
		if err := c.Reply(msg); err != nil {
			onError(err)
		}
	}
	err := s.SetOptions(
		server.WithErrorHandler(onError),
		server.WithConnectionFactory(func(nc net.Conn) (*connection.Connection, error) {
			var c *connection.Connection
			ready := make(chan struct{}) // the read loop starts inside NewFrom, before c is assigned
			rd := reader{reject: func(partial *moov.Message, err error) {
				onError(err)
				go func() {
					<-ready
					if rep, err := formatErrorReply(partial); err == nil {
						reply(c, rep)
					}
				}()
			}}
			inbound := func(c *connection.Connection, req *moov.Message) {
				mti, _ := req.GetMTI()
				if _, ok := replyMTI[mti]; !ok {
					onError(fmt.Errorf("inbound message with MTI %q is not a request", mti))
					return
				}
				reply(c, h(req))
			}
			c, err := connection.NewFrom(nc, Spec(), nil, nil, connOptions(onError, rd, inbound)...)
			if err != nil {
				return nil, err
			}
			close(ready)
			return c, nil
		}),
	)
	if err != nil {
		panic(fmt.Errorf("iso8583 server options: %w", err))
	}
	return &Server{s}
}

// Start listens on addr; use "127.0.0.1:0" for a free port.
func (s *Server) Start(addr string) error { return s.s.Start(addr) }

// Addr is the listening address, valid after Start.
func (s *Server) Addr() string { return s.s.Addr }

// Close stops listening and closes every connection.
func (s *Server) Close() { s.s.Close() }
