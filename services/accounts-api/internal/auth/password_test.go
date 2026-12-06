package auth

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestPassword_HashesAsArgon2idAndVerifies(t *testing.T) {
	h, err := NewHasher()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	phc, err := h.Hash(ctx, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(phc, "$argon2id$v=19$m=19456,t=2,p=1$") || strings.Contains(phc, "correct horse") {
		t.Fatalf("hash %q is not a PHC argon2id string", phc)
	}
	other, _ := h.Hash(ctx, "correct horse")
	if other == phc {
		t.Fatal("two hashes of one password are equal: the salt is not random")
	}
	if ok, err := h.Verify(ctx, "correct horse", phc); err != nil || !ok {
		t.Fatalf("right password: %v, %v", ok, err)
	}
	if ok, err := h.Verify(ctx, "wrong horse", phc); err != nil || ok {
		t.Fatalf("wrong password: %v, %v", ok, err)
	}
}

func TestPassword_VerifyRefusesMalformedHash(t *testing.T) {
	h, err := NewHasher()
	if err != nil {
		t.Fatal(err)
	}
	for _, phc := range []string{"", "plaintext", "$argon2i$v=19$m=1,t=1,p=1$AA$AA", "$argon2id$v=19$m=x$AA$AA"} {
		if _, err := h.Verify(context.Background(), "p", phc); err == nil {
			t.Errorf("%q was accepted", phc)
		}
	}
}

func TestHasher_CapsConcurrentHashes(t *testing.T) {
	h, err := NewHasher()
	if err != nil {
		t.Fatal(err)
	}
	for range MaxConcurrentHashes {
		h.slots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := h.Hash(ctx, "p"); err == nil {
		t.Fatal("a hash ran with every slot taken")
	}
}
