// Package relsign signs a release's checksums.txt and verifies it before an update is installed. The checksums prove
// a download is the release's file; the signature proves the release was made with a key the maintainers hold, so
// control of the GitHub account alone is not enough to push a binary to every installed copy.
package relsign

import (
	"crypto/ed25519"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// SigName is the release asset that holds the signature of checksums.txt.
const SigName = "checksums.txt.sig"

//go:embed release_keys.pub
var embedded string

// Keys are the public keys this build trusts. Several can be listed, so a new key can ship before the old one retires.
func Keys() ([]ed25519.PublicKey, error) { return ParseKeys(embedded) }

// ParseKeys reads one base64 public key per line; blank lines and # comments are skipped.
func ParseKeys(text string) ([]ed25519.PublicKey, error) {
	var out []ed25519.PublicKey
	for i, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(l)
		if err != nil || len(b) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("release key on line %d is not a base64 Ed25519 public key", i+1)
		}
		out = append(out, b)
	}
	return out, nil
}

// Generate returns a new key pair in the text forms the other functions read.
func Generate() (public, private string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(pub), base64.StdEncoding.EncodeToString(priv.Seed()), nil
}

// Sign returns the base64 signature of msg under a private key from Generate. It refuses a key none of keys
// matches: installed copies would reject that release.
func Sign(private string, keys []ed25519.PublicKey, msg []byte) (string, error) {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(private))
	if err != nil || len(seed) != ed25519.SeedSize {
		return "", errors.New("the signing key is not a base64 Ed25519 private key")
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), msg))
	if err := Verify(keys, msg, []byte(sig)); err != nil {
		return "", errors.New("the signing key does not belong to any public key in release_keys.pub")
	}
	return sig, nil
}

// Verify checks sig, as Sign returned it, against every trusted key.
func Verify(keys []ed25519.PublicKey, msg, sig []byte) error {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err == nil && len(b) == ed25519.SignatureSize {
		for _, k := range keys {
			if ed25519.Verify(k, msg, b) {
				return nil
			}
		}
	}
	return errors.New("the release signature is not valid")
}
