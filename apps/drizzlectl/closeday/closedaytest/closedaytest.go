// Package closedaytest is a stand-in for pour's CloseDay and GetBatch, for tests of code that uses closeday.
package closedaytest

import (
	"context"

	"google.golang.org/grpc"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
)

// Pour starts every date it is asked to close as running and answers GetBatch from Statuses[date], one status per call;
// the last one repeats, and a date with none is settled. A batch's net is Nets[date], 527 for a date with none. A blocked
// batch carries BlockReason and a settled one TxHash. CloseErr, when set, fails CloseDay; GetErr fails GetBatch. It is
// for one goroutine.
type Pour struct {
	Statuses    map[string][]string
	Nets        map[string]int64
	BlockReason string
	TxHash      string
	CloseErr    error
	GetErr      error

	Closed []string // every date CloseDay was asked for
	Polls  int      // GetBatch calls
}

// CloseDay records the date and starts it.
func (p *Pour) CloseDay(_ context.Context, in *pourv1.CloseDayRequest, _ ...grpc.CallOption) (*pourv1.CloseDayResponse, error) {
	p.Closed = append(p.Closed, in.GetBusinessDate())
	if p.CloseErr != nil {
		return nil, p.CloseErr
	}
	return &pourv1.CloseDayResponse{Batch: &pourv1.Batch{BusinessDate: in.GetBusinessDate(), Status: "running"}}, nil
}

// GetBatch answers with the date's next status.
func (p *Pour) GetBatch(_ context.Context, in *pourv1.GetBatchRequest, _ ...grpc.CallOption) (*pourv1.GetBatchResponse, error) {
	p.Polls++
	if p.GetErr != nil {
		return nil, p.GetErr
	}
	st, date := "settled", in.GetBusinessDate()
	if q := p.Statuses[date]; len(q) > 0 {
		st = q[0]
		if len(q) > 1 {
			p.Statuses[date] = q[1:]
		}
	}
	net, ok := p.Nets[date]
	if !ok {
		net = 527
	}
	b := &pourv1.Batch{BusinessDate: date, Status: st, RecordCount: 2, NetMinor: net}
	switch st {
	case "blocked":
		b.BlockReason = p.BlockReason
	case "settled":
		b.TxHash = p.TxHash
	}
	return &pourv1.GetBatchResponse{Batch: b}, nil
}
