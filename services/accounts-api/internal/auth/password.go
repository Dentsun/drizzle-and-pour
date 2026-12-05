package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// argon2id parameters, the same as Allowance's owners (ADR 0039): 19 MiB of memory, two passes, one lane.
const (
	argonMemoryKiB = 19456
	argonTime      = 2
	argonThreads   = 1
	saltBytes      = 16
	keyBytes       = 32

	// MaxConcurrentHashes caps hashes in flight: each holds 19 MiB, so unbounded sign-ups would exhaust memory.
	// shortcut: no per-IP or per-email rate limit, and a slot wait is bounded only by the request context, so a flood of bogus logins can starve real ones; add a limiter before real traffic (no task owns it yet).
	MaxConcurrentHashes = 4
)

var b64 = base64.RawStdEncoding

// Hasher hashes and verifies passwords with argon2id, at most MaxConcurrentHashes at a time.
type Hasher struct {
	slots chan struct{}
	// dummy is verified against when the email is unknown, so a login takes as long either way.
	dummy string
}

// NewHasher returns a Hasher with its dummy hash ready.
func NewHasher() (*Hasher, error) {
	h := &Hasher{slots: make(chan struct{}, MaxConcurrentHashes)}
	var err error
	if h.dummy, err = h.Hash(context.Background(), "dummy password for unknown emails"); err != nil {
		return nil, err
	}
	return h, nil
}

func (h *Hasher) acquire(ctx context.Context) (release func(), err error) {
	select {
	case h.slots <- struct{}{}:
		return func() { <-h.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Hash returns the password as a PHC string: $argon2id$v=19$m=19456,t=2,p=1$<salt>$<key>.
func (h *Hasher) Hash(ctx context.Context, password string) (string, error) {
	release, err := h.acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemoryKiB, argonThreads, keyBytes)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemoryKiB, argonTime, argonThreads, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// Verify reports whether password matches the PHC string, in constant time.
func (h *Hasher) Verify(ctx context.Context, password, phc string) (bool, error) {
	salt, want, m, t, p, err := parsePHC(phc)
	if err != nil {
		return false, err
	}
	release, err := h.acquire(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	got := argon2.IDKey([]byte(password), salt, t, m, p, keyBytes)
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// VerifyUnknown spends the time of a real check and reports false, for a login with no matching customer.
func (h *Hasher) VerifyUnknown(ctx context.Context, password string) error {
	_, err := h.Verify(ctx, password, h.dummy)
	return err
}

func parsePHC(phc string) (salt, key []byte, memory, time uint32, threads uint8, err error) {
	bad := errors.New("auth: malformed password hash")
	parts := strings.Split(phc, "$")
	if len(parts) != 6 || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return nil, nil, 0, 0, 0, bad
	}
	if _, err = fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &time, &threads); err != nil {
		return nil, nil, 0, 0, 0, bad
	}
	if salt, err = b64.DecodeString(parts[4]); err != nil {
		return nil, nil, 0, 0, 0, bad
	}
	if key, err = b64.DecodeString(parts[5]); err != nil || len(key) == 0 {
		return nil, nil, 0, 0, 0, bad
	}
	return salt, key, memory, time, threads, nil
}
