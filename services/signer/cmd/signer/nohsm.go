//go:build !softhsm

package main

import (
	"errors"

	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/keys"
)

// openKeys refuses: without the softhsm tag there is no HSM, and the signer never holds keys anywhere else.
func openKeys(config.HSM) (keys.Keys, func() error, error) {
	return nil, nil, errors.New("signer built without the softhsm tag: build deploy/docker/signer.Dockerfile")
}
