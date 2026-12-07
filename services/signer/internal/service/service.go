// Package service implements signer.v1.SignerService. It looks keys up in the signer's database, asks policy whether a
// request may be signed, signs through the key store, and logs every signing request, so a repeat returns the stored
// result and is never signed again.
package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/keys"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/policy"
)

// TreasuryLabel is the treasury key's label. Only it may have the treasury purpose, so there is one treasury.
const TreasuryLabel = "treasury"

const allowed = signerv1.SignerReason_SIGNER_REASON_UNSPECIFIED

var (
	purposeNames = map[signerv1.KeyPurpose]string{
		signerv1.KeyPurpose_KEY_PURPOSE_TREASURY: "treasury",
		signerv1.KeyPurpose_KEY_PURPOSE_DEPOSIT:  "deposit",
	}
	purposes = map[string]signerv1.KeyPurpose{"treasury": signerv1.KeyPurpose_KEY_PURPOSE_TREASURY, "deposit": signerv1.KeyPurpose_KEY_PURPOSE_DEPOSIT}
)

// Service is the SignerService server.
type Service struct {
	signerv1.UnimplementedSignerServiceServer
	pool   *pgxpool.Pool
	keys   keys.Keys
	policy policy.Config
	clock  clock.Clock
}

// New returns the server. k holds the keys; p says what may be signed.
func New(pool *pgxpool.Pool, k keys.Keys, p policy.Config, clk clock.Clock) *Service {
	return &Service{pool: pool, keys: k, policy: p, clock: clk}
}

// SyncAllowList makes the allow_list table equal to the configured recipients, so it shows what this signer allows.
func (s *Service) SyncAllowList(ctx context.Context) error {
	addrs := make([]string, 0, len(s.policy.Recipients))
	for a := range s.policy.Recipients {
		addrs = append(addrs, a.Hex())
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.DeleteOtherRecipients(ctx, addrs); err != nil {
			return err
		}
		return q.AddRecipients(ctx, db.AddRecipientsParams{Addresses: addrs, AddedAt: s.clock.Now()})
	})
}

// CreateKey makes a key under the label, or returns the one already there. A lock on the label makes concurrent calls
// take turns, so the HSM is asked once.
func (s *Service) CreateKey(ctx context.Context, req *signerv1.CreateKeyRequest) (*signerv1.CreateKeyResponse, error) {
	label := req.GetLabel()
	purpose, ok := purposeNames[req.GetPurpose()]
	if label == "" || !ok {
		return nil, status.Error(codes.InvalidArgument, "label and purpose are required")
	}
	var key *signerv1.Key
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.Lock(ctx, "key:"+label); err != nil {
			return err
		}
		row, err := q.GetKey(ctx, label)
		if err == nil {
			if row.Purpose != purpose {
				return refuse(signerv1.SignerReason_SIGNER_REASON_KEY_REUSED)
			}
			key = keyOf(row)
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if (req.GetPurpose() == signerv1.KeyPurpose_KEY_PURPOSE_TREASURY) != (label == TreasuryLabel) {
			return refuse(signerv1.SignerReason_SIGNER_REASON_MALFORMED)
		}
		addr, genErr := s.keys.GenerateKey(label)
		if genErr != nil {
			// The HSM refuses a taken label: a key it made just before a crash, whose row was never written, is adopted.
			if addr, err = keys.Address(s.keys, label); err != nil {
				return unavailable("create key", errors.Join(genErr, err))
			}
		}
		key = &signerv1.Key{Label: label, Address: addr.Hex(), Purpose: req.GetPurpose()}
		return q.InsertKey(ctx, db.InsertKeyParams{Label: label, Address: key.GetAddress(), Purpose: purpose, CreatedAt: s.clock.Now()})
	})
	if err != nil {
		return nil, grpcError("create key", err)
	}
	return &signerv1.CreateKeyResponse{Key: key}, nil
}

// GetAddress returns an existing key.
func (s *Service) GetAddress(ctx context.Context, req *signerv1.GetAddressRequest) (*signerv1.GetAddressResponse, error) {
	if req.GetLabel() == "" {
		return nil, status.Error(codes.InvalidArgument, "label is required")
	}
	row, err := db.New(s.pool).GetKey(ctx, req.GetLabel())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refuse(signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY)
	}
	if err != nil {
		return nil, grpcError("get address", err)
	}
	return &signerv1.GetAddressResponse{Key: keyOf(row)}, nil
}

// SignTransaction signs one of the three allowed transactions with the treasury key.
func (s *Service) SignTransaction(ctx context.Context, req *signerv1.SignTransactionRequest) (*signerv1.SignTransactionResponse, error) {
	resp := &signerv1.SignTransactionResponse{}
	err := s.sign(ctx, "SignTransaction", req.GetIdempotencyKey(), req.GetKeyLabel(), req, resp,
		func(_ *db.Queries, key *policy.Key) (signerv1.SignerReason, error) {
			tx, reason := s.policy.Transaction(key, req)
			if reason != allowed {
				return reason, nil
			}
			signed, err := keys.SignTransaction(s.keys, req.GetKeyLabel(), tx)
			if err != nil {
				return 0, unavailable("sign transaction", err)
			}
			if resp.RawTx, err = signed.MarshalBinary(); err != nil {
				return 0, err
			}
			resp.TxHash = signed.Hash().Hex()
			return allowed, nil
		})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// SignTransferAuthorization signs an EIP-3009 authorization that pays the treasury, with a deposit key.
func (s *Service) SignTransferAuthorization(ctx context.Context, req *signerv1.SignTransferAuthorizationRequest) (*signerv1.SignTransferAuthorizationResponse, error) {
	resp := &signerv1.SignTransferAuthorizationResponse{}
	err := s.sign(ctx, "SignTransferAuthorization", req.GetIdempotencyKey(), req.GetKeyLabel(), req, resp,
		func(q *db.Queries, key *policy.Key) (signerv1.SignerReason, error) {
			var treasury *common.Address
			switch addr, err := q.TreasuryAddress(ctx); {
			case err == nil:
				a := common.HexToAddress(addr)
				treasury = &a
			case !errors.Is(err, pgx.ErrNoRows):
				return 0, err
			}
			digest, reason := s.policy.Authorization(key, treasury, req)
			if reason != allowed {
				return reason, nil
			}
			sig, err := keys.SignDigest(s.keys, req.GetKeyLabel(), digest)
			if err != nil {
				return 0, unavailable("sign authorization", err)
			}
			resp.Signature = sig
			return allowed, nil
		})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// signFunc checks a request against policy and, when allowed, signs it into the response. It runs inside sign's
// transaction, through q.
type signFunc func(q *db.Queries, key *policy.Key) (signerv1.SignerReason, error)

// sign runs a signing request at most once per idempotency key. Under a lock on the key it replays the logged outcome
// of the same request (the stored response, or the refusal), refuses KEY_REUSED for a different one, and otherwise
// runs do and logs what it gave. A refusal is logged and committed before it is returned.
func (s *Service) sign(ctx context.Context, method, idemKey, label string, req, resp proto.Message, do signFunc) error {
	if idemKey == "" || label == "" {
		return status.Error(codes.InvalidArgument, "idempotency_key and key_label are required")
	}
	request, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return grpcError(method, err)
	}
	var reason signerv1.SignerReason
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.Lock(ctx, "sign:"+idemKey); err != nil {
			return err
		}
		prev, err := q.GetSignLog(ctx, idemKey)
		if err == nil {
			switch {
			case prev.Method != method || !bytes.Equal(prev.Request, request):
				reason = signerv1.SignerReason_SIGNER_REASON_KEY_REUSED
			case prev.Reason != nil:
				reason = signerv1.SignerReason(signerv1.SignerReason_value[*prev.Reason])
			default:
				return proto.Unmarshal(prev.Response, resp)
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		key, err := lookupKey(ctx, q, label)
		if err != nil {
			return err
		}
		if reason, err = do(q, key); err != nil {
			return err
		}
		row := db.InsertSignLogParams{IdempotencyKey: idemKey, Method: method, KeyLabel: label, Request: request, CreatedAt: s.clock.Now()}
		if reason == allowed {
			if row.Response, err = proto.Marshal(resp); err != nil {
				return err
			}
		} else {
			name := reason.String()
			row.Reason = &name
		}
		return q.InsertSignLog(ctx, row)
	})
	if err != nil {
		return grpcError(method, err)
	}
	if reason != allowed {
		return refuse(reason)
	}
	return nil
}

// lookupKey returns the key under label, or nil when there is none.
func lookupKey(ctx context.Context, q *db.Queries, label string) (*policy.Key, error) {
	row, err := q.GetKey(ctx, label)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &policy.Key{Address: common.HexToAddress(row.Address), Purpose: purposes[row.Purpose]}, nil
}

func keyOf(row db.GetKeyRow) *signerv1.Key {
	return &signerv1.Key{Label: row.Label, Address: row.Address, Purpose: purposes[row.Purpose]}
}

// refuse is the PermissionDenied status with the reason as its SignerError detail.
func refuse(reason signerv1.SignerReason) error {
	st, err := status.New(codes.PermissionDenied, "refused: "+reason.String()).WithDetails(&signerv1.SignerError{Reason: reason})
	if err != nil {
		return status.Error(codes.Internal, "build refusal")
	}
	return st.Err()
}

// unavailable is the HSM failing: the caller retries.
func unavailable(op string, err error) error {
	slog.Warn("signer: key store unavailable", "op", op, "err", err)
	return status.Error(codes.Unavailable, op+": the key store is unavailable; retry")
}

// grpcError passes a status error through and turns anything else into Internal.
func grpcError(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	slog.Error("signer call failed", "op", op, "err", err)
	return status.Error(codes.Internal, op+" failed")
}
