package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRehashPasswordKnownAnswer pins the argon2id parameters and output that stored account passwords depend on. the
// expected hash was produced on golang.org/x/crypto v0.57.0 and independently with
// `openssl kdf -keylen 32 -kdfopt iter:1 -kdfopt memcost:3072 -kdfopt lanes:4 ARGON2ID`. a mismatch means that existing
// accounts can no longer sign in.
func TestRehashPasswordKnownAnswer(t *testing.T) {
	const password = "correct horse battery staple"
	const storedSalt = "AAECAwQFBgcICQ==" // bytes 0 through 9, the length salt() produces
	const storedHash = "Pc7vInEsjNpH6tT+5B1/zGbFDP3WvFeLU5fh3Oiz6n0="

	hashed, err := rehashPassword(password, storedSalt)
	require.NoError(t, err)
	require.Equal(t, storedHash, hashed.Password)
	require.Equal(t, storedSalt, hashed.Salt)

	wrong, err := rehashPassword(password+" ", storedSalt)
	require.NoError(t, err)
	require.NotEqual(t, storedHash, wrong.Password)

	_, err = rehashPassword(password, "not base64")
	require.Error(t, err)
}
