//go:build softhsm

package hsm

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/miekg/pkcs11"
)

// secp256k1Params is the DER encoding of the curve OID 1.3.132.0.10.
var secp256k1Params = []byte{0x06, 0x05, 0x2b, 0x81, 0x04, 0x00, 0x0a}

// Module is a logged-in session on one PKCS#11 token. A session is not safe for
// concurrent use, so every call holds mu.
type Module struct {
	mu      sync.Mutex
	ctx     *pkcs11.Ctx
	session pkcs11.SessionHandle
	closed  bool
}

var errClosed = errors.New("hsm module is closed")

// Open loads the PKCS#11 library at lib and logs in to the token labelled tokenLabel.
func Open(lib, tokenLabel, pin string) (*Module, error) {
	ctx := pkcs11.New(lib)
	if ctx == nil {
		return nil, fmt.Errorf("load pkcs11 library %q", lib)
	}
	if err := ctx.Initialize(); err != nil {
		ctx.Destroy()
		return nil, fmt.Errorf("initialize pkcs11: %w", err)
	}
	m, err := login(ctx, tokenLabel, pin)
	if err != nil {
		_ = ctx.Finalize()
		ctx.Destroy()
		return nil, err
	}
	return m, nil
}

func login(ctx *pkcs11.Ctx, tokenLabel, pin string) (*Module, error) {
	slots, err := ctx.GetSlotList(true)
	if err != nil {
		return nil, fmt.Errorf("list slots: %w", err)
	}
	for _, slot := range slots {
		info, err := ctx.GetTokenInfo(slot)
		if err != nil || info.Label != tokenLabel {
			continue
		}
		session, err := ctx.OpenSession(slot, pkcs11.CKF_SERIAL_SESSION|pkcs11.CKF_RW_SESSION)
		if err != nil {
			return nil, fmt.Errorf("open session: %w", err)
		}
		if err := ctx.Login(session, pkcs11.CKU_USER, pin); err != nil {
			_ = ctx.CloseSession(session)
			return nil, fmt.Errorf("login: %w", err)
		}
		return &Module{ctx: ctx, session: session}, nil
	}
	return nil, fmt.Errorf("no token labelled %q", tokenLabel)
}

// Close logs out and unloads the library. Closing twice is a no-op.
func (m *Module) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	err := errors.Join(m.ctx.Logout(m.session), m.ctx.CloseSession(m.session), m.ctx.Finalize())
	m.ctx.Destroy()
	return err
}

// GenerateKey creates a non-extractable secp256k1 key pair labelled label on the
// token and returns its Ethereum address. It fails if either half of a key with
// that label already exists, because signing needs exactly one of each.
func (m *Module) GenerateKey(label string) (common.Address, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return common.Address{}, errClosed
	}
	for _, class := range []uint{pkcs11.CKO_PUBLIC_KEY, pkcs11.CKO_PRIVATE_KEY} {
		handles, err := m.findAll(class, label)
		if err != nil {
			return common.Address{}, err
		}
		if len(handles) > 0 {
			return common.Address{}, fmt.Errorf("a key labelled %q already exists", label)
		}
	}

	public := []*pkcs11.Attribute{
		pkcs11.NewAttribute(pkcs11.CKA_LABEL, label),
		pkcs11.NewAttribute(pkcs11.CKA_TOKEN, true),
		pkcs11.NewAttribute(pkcs11.CKA_VERIFY, true),
		pkcs11.NewAttribute(pkcs11.CKA_EC_PARAMS, secp256k1Params),
	}
	private := []*pkcs11.Attribute{
		pkcs11.NewAttribute(pkcs11.CKA_LABEL, label),
		pkcs11.NewAttribute(pkcs11.CKA_TOKEN, true),
		pkcs11.NewAttribute(pkcs11.CKA_SIGN, true),
		pkcs11.NewAttribute(pkcs11.CKA_PRIVATE, true),
		pkcs11.NewAttribute(pkcs11.CKA_SENSITIVE, true),
		pkcs11.NewAttribute(pkcs11.CKA_EXTRACTABLE, false),
	}
	mech := []*pkcs11.Mechanism{pkcs11.NewMechanism(pkcs11.CKM_EC_KEY_PAIR_GEN, nil)}
	pubHandle, _, err := m.ctx.GenerateKeyPair(m.session, mech, public, private)
	if err != nil {
		return common.Address{}, fmt.Errorf("generate key pair: %w", err)
	}
	pub, err := m.publicKey(pubHandle)
	if err != nil {
		return common.Address{}, err
	}
	return crypto.PubkeyToAddress(*pub), nil
}

// SignHash signs hash with the private key labelled label and returns the
// 65-byte r||s||v signature Ethereum expects.
func (m *Module) SignHash(label string, hash common.Hash) ([]byte, error) {
	raw, pub, err := m.signRaw(label, hash)
	if err != nil {
		return nil, err
	}
	return ToEthereumSignature(raw, hash, pub)
}

// signRaw returns the token's own 64-byte r||s signature and the key's public half.
func (m *Module) signRaw(label string, hash common.Hash) ([]byte, *ecdsa.PublicKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, nil, errClosed
	}

	pubHandle, err := m.find(pkcs11.CKO_PUBLIC_KEY, label)
	if err != nil {
		return nil, nil, err
	}
	pub, err := m.publicKey(pubHandle)
	if err != nil {
		return nil, nil, err
	}
	priv, err := m.find(pkcs11.CKO_PRIVATE_KEY, label)
	if err != nil {
		return nil, nil, err
	}
	if err := m.ctx.SignInit(m.session, []*pkcs11.Mechanism{pkcs11.NewMechanism(pkcs11.CKM_ECDSA, nil)}, priv); err != nil {
		return nil, nil, fmt.Errorf("sign init: %w", err)
	}
	raw, err := m.ctx.Sign(m.session, hash[:])
	if err != nil {
		return nil, nil, fmt.Errorf("sign: %w", err)
	}
	return raw, pub, nil
}

func (m *Module) find(class uint, label string) (pkcs11.ObjectHandle, error) {
	handles, err := m.findAll(class, label)
	if err != nil {
		return 0, err
	}
	if len(handles) != 1 {
		return 0, fmt.Errorf("found %d objects labelled %q, want 1", len(handles), label)
	}
	return handles[0], nil
}

// findAll returns up to two matches, enough to tell none, one and several apart.
func (m *Module) findAll(class uint, label string) ([]pkcs11.ObjectHandle, error) {
	template := []*pkcs11.Attribute{
		pkcs11.NewAttribute(pkcs11.CKA_CLASS, class),
		pkcs11.NewAttribute(pkcs11.CKA_LABEL, label),
	}
	if err := m.ctx.FindObjectsInit(m.session, template); err != nil {
		return nil, fmt.Errorf("find %q: %w", label, err)
	}
	handles, _, err := m.ctx.FindObjects(m.session, 2)
	if finalErr := m.ctx.FindObjectsFinal(m.session); err == nil {
		err = finalErr
	}
	if err != nil {
		return nil, fmt.Errorf("find %q: %w", label, err)
	}
	return handles, nil
}

func (m *Module) publicKey(handle pkcs11.ObjectHandle) (*ecdsa.PublicKey, error) {
	attrs, err := m.ctx.GetAttributeValue(m.session, handle, []*pkcs11.Attribute{pkcs11.NewAttribute(pkcs11.CKA_EC_POINT, nil)})
	if err != nil {
		return nil, fmt.Errorf("read public key: %w", err)
	}
	return parseECPoint(attrs[0].Value)
}
