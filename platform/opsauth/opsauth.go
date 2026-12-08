// Package opsauth is basic auth on the ops gRPC of pour and recon (ADR 0104): server interceptors that refuse an RPC
// without the operator's credentials, and the per-RPC credentials every caller sends. Both sides read the same variables:
// DRIZZLE_OPS_USER and DRIZZLE_OPS_PASSWORD, with DRIZZLE_OPS_AUTH_REQUIRED making an unset password fatal.
package opsauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// MinPasswordBytes is the shortest password accepted. The stored digest is unsalted SHA-256, which is safe only for a
// long random password, as make hosted-secrets generates; a password a person chooses would need a slow hash.
const MinPasswordBytes = 32

// Config holds the operator's credentials. The zero value is auth off: a server checks nothing and a client sends nothing.
type Config struct {
	user, password string
}

// FromEnv reads DRIZZLE_OPS_USER, DRIZZLE_OPS_PASSWORD and DRIZZLE_OPS_AUTH_REQUIRED. Both credentials are set, or
// neither; the password is at least MinPasswordBytes. With auth required, unset credentials are an error, so the service
// refuses to start. Errors name the variables, never their values.
func FromEnv() (Config, error) {
	user, password := os.Getenv("DRIZZLE_OPS_USER"), os.Getenv("DRIZZLE_OPS_PASSWORD")
	required := false
	if v := os.Getenv("DRIZZLE_OPS_AUTH_REQUIRED"); v != "" {
		var err error
		if required, err = strconv.ParseBool(v); err != nil {
			return Config{}, errors.New("config: DRIZZLE_OPS_AUTH_REQUIRED must be 1 or 0")
		}
	}
	switch {
	case user == "" && password == "" && required:
		return Config{}, errors.New("config: DRIZZLE_OPS_AUTH_REQUIRED is set but DRIZZLE_OPS_USER and DRIZZLE_OPS_PASSWORD are not")
	case (user == "") != (password == ""):
		return Config{}, errors.New("config: set both DRIZZLE_OPS_USER and DRIZZLE_OPS_PASSWORD, or neither")
	case password != "" && len(password) < MinPasswordBytes:
		return Config{}, fmt.Errorf("config: DRIZZLE_OPS_PASSWORD must be at least %d bytes (make hosted-secrets generates one)", MinPasswordBytes)
	}
	return Config{user: user, password: password}, nil
}

// ServerOptions are the unary and stream interceptors that refuse an RPC without the credentials, health checks included;
// none when auth is off. Only the digest is kept.
func (c Config) ServerOptions() []grpc.ServerOption {
	if c.password == "" {
		return nil
	}
	want := digest(c.user, c.password)
	check := func(ctx context.Context) error {
		got := digest(credentialsFrom(ctx))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			return status.Error(codes.Unauthenticated, "the ops gRPC needs the operator's user name and password")
		}
		return nil
	}
	return []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			if err := check(ctx); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}),
		grpc.ChainStreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
			if err := check(ss.Context()); err != nil {
				return err
			}
			return next(srv, ss)
		}),
	}
}

// DialOption makes a client send the credentials on every RPC; it does nothing when auth is off.
func (c Config) DialOption() grpc.DialOption {
	if c.password == "" {
		return grpc.EmptyDialOption{}
	}
	return grpc.WithPerRPCCredentials(basic{header: "Basic " + base64.StdEncoding.EncodeToString([]byte(c.user+":"+c.password))})
}

// basic is the per-RPC credentials. The ops ports are plaintext on the host or the cluster network, which has no ingress
// for them, so it does not require transport security; gRPC would refuse to send it otherwise.
type basic struct{ header string }

func (b basic) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": b.header}, nil
}

func (basic) RequireTransportSecurity() bool { return false }

// digest hashes both sides before the constant-time compare, so neither the content nor the length of the credentials
// shows in the time a refusal takes.
func digest(user, password string) [sha256.Size]byte {
	return sha256.Sum256([]byte(user + "\x00" + password))
}

func credentialsFrom(ctx context.Context) (user, password string) {
	values := metadata.ValueFromIncomingContext(ctx, "authorization")
	if len(values) != 1 {
		return "", ""
	}
	encoded, ok := strings.CutPrefix(values[0], "Basic ")
	if !ok {
		return "", ""
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", ""
	}
	user, password, _ = strings.Cut(string(raw), ":")
	return user, password
}
