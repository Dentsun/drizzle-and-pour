//go:build softhsm

package main

import (
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/hsm"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/keys"
)

var _ keys.Keys = (*hsm.Module)(nil)

// openKeys logs in to the HSM token.
func openKeys(c config.HSM) (keys.Keys, func() error, error) {
	m, err := hsm.Open(c.Lib, c.Token, c.PIN)
	if err != nil {
		return nil, nil, err
	}
	return m, m.Close, nil
}
