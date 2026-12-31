package security

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// keyHashMethod names the method in front of a hash, so that another one can be added
	// later without guessing which one a config means.
	keyHashMethod = "sha256:"

	// newKeyPrefix lets people and secret scanners see what a key is for.
	newKeyPrefix = "cholla_"
	newKeyBytes  = 32
)

// NewClientKey returns a random key and what goes into key_hash for it.
func NewClientKey() (key, hash string) {
	random := make([]byte, newKeyBytes)
	_, _ = rand.Read(random) // never fails
	key = newKeyPrefix + base64.RawURLEncoding.EncodeToString(random)
	return key, HashClientKey(key)
}

// HashClientKey returns what goes into key_hash for key.
//
// A fast hash without a salt is right here, unlike for passwords: a key is long and random,
// so nobody can try out all keys however fast that goes, and no two are alike. It is worked
// out for every request, which a slow one would turn into a way to keep Olla busy.
func HashClientKey(key string) string {
	hash := hashKey(key)
	return keyHashMethod + hex.EncodeToString(hash[:])
}

func hashKey(key string) [sha256.Size]byte { return sha256.Sum256([]byte(key)) }

// parseKeyHash reads a key_hash. Its errors never repeat it: it may be a key that somebody
// put in the wrong place.
func parseKeyHash(text string) (hash [sha256.Size]byte, err error) {
	digits, ok := strings.CutPrefix(text, keyHashMethod)
	if !ok {
		return hash, fmt.Errorf("key_hash must begin with %q", keyHashMethod)
	}
	decoded, err := hex.DecodeString(digits)
	if err != nil || len(decoded) != len(hash) {
		return hash, errors.New("key_hash must be " + keyHashMethod + " and 64 hexadecimal digits")
	}
	if hash = [sha256.Size]byte(decoded); hash == hashKey("") {
		return hash, errors.New("key_hash is that of an empty key")
	}
	return hash, nil
}
