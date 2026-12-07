// Package queue is recon's exception queue: it opens an exception once per (business date, type, ref) and announces
// it on drizzle.recon.v1 in the same transaction. Recon's checks and its consumer both open exceptions through it.
package queue

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/match"
)

// DateLayout is a business date.
const DateLayout = "2006-01-02"

// Open opens the finding as an exception for the date and publishes recon.exception.opened. It reports false, and
// publishes nothing, when the exception already exists, open or resolved: a resolved one never reopens.
func Open(ctx context.Context, tx pgx.Tx, now, date time.Time, f match.Finding) (bool, error) {
	ex, err := db.New(tx).OpenException(ctx, db.OpenExceptionParams{BusinessDate: date, Type: f.Type, Ref: f.Ref, Detail: f.Detail, Now: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	d := date.Format(DateLayout)
	ev, err := outbox.Enveloped("recon", d, "recon.exception.opened", now, otel.Traceparent(ctx), &eventsv1.ReconExceptionOpened{
		ExceptionId: ex.ID.String(), BusinessDate: d, Type: ex.Type, Ref: ex.Ref, Detail: ex.Detail,
	})
	if err != nil {
		return false, err
	}
	return true, outbox.Insert(ctx, tx, ev)
}

// Proto is the exception as the API returns it.
func Proto(e db.Exception) *reconv1.Exception {
	out := &reconv1.Exception{
		Id: e.ID.String(), BusinessDate: e.BusinessDate.Format(DateLayout), Type: e.Type, Ref: e.Ref, Detail: e.Detail,
		Status: e.Status, OpenedAt: timestamppb.New(e.OpenedAt),
	}
	if e.Note != nil {
		out.Note = *e.Note
	}
	if e.ResolvedAt != nil {
		out.ResolvedAt = timestamppb.New(*e.ResolvedAt)
	}
	return out
}
