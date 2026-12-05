package service

import (
	"fmt"
	"strings"
)

// maxTextBytes caps every caller-supplied key, ID and account code. Postgres refuses a NUL byte (SQLSTATE 22021)
// and an oversized index entry (54000), and either would otherwise surface as Internal.
const maxTextBytes = 256

// checkText refuses text Postgres could not store, as bad input.
func checkText(name, s string) error {
	switch {
	case len(s) > maxTextBytes:
		return invalid(fmt.Sprintf("%s is longer than %d bytes", name, maxTextBytes))
	case strings.ContainsRune(s, 0):
		return invalid(name + " contains a NUL byte")
	}
	return nil
}
