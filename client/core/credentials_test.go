//go:build !harness && !botlive

package core

import (
	"bytes"
	"testing"

	"decred.org/dcrdex/client/mnemonic"
	"decred.org/dcrdex/dex/encrypt"
)

// tSeedCrypter is the inner crypter generateCredentials makes from a seed: it
// keeps the seed it encrypts.
type tSeedCrypter struct {
	tCrypter
	seed []byte
}

func (c *tSeedCrypter) Encrypt(b []byte) ([]byte, error) {
	c.seed = b
	return bytes.Clone(b), nil
}

// TestGenerateCredentialsClearsSeed checks that the seed, new or restored, is
// zeroed once its credentials are made.
func TestGenerateCredentialsClearsSeed(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	_, restored := mnemonic.New()
	for _, optionalSeed := range []*string{nil, &restored} {
		var inner *tSeedCrypter
		rig.core.newCrypter = func([]byte) encrypt.Crypter {
			if inner == nil { // the inner crypter is made first, the outer one after
				inner = new(tSeedCrypter)
				return inner
			}
			return new(tCrypter)
		}
		if _, _, _, err := rig.core.generateCredentials(tPW, optionalSeed); err != nil {
			t.Fatalf("generateCredentials: %v", err)
		}
		if len(inner.seed) == 0 || !bytes.Equal(inner.seed, make([]byte, len(inner.seed))) {
			t.Fatalf("seed not cleared (restored: %t)", optionalSeed != nil)
		}
	}
}
