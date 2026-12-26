package update

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// KeyFile is the public key of the releases, in the directory of the kit.
// A release brings the key that verifies the next one.
const KeyFile = "release-key.pub"

// versionPattern is a release the Updates page may ask for. The version is
// written in an address and in a file name: it holds nothing else.
var versionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// archiveName is the archive a release publishes for a version.
func archiveName(version string) string {
	return "unas-pro-kit-" + version + ".tar.gz"
}

// loadKey reads the Ed25519 public key that verifies the releases.
func loadKey(path string) (ed25519.PublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the key of the releases: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, fmt.Errorf("the key of the releases %s is not a public key in PEM", path)
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("read the key of the releases %s: %w", path, err)
	}
	key, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("the key of the releases %s is not an Ed25519 key", path)
	}
	return key, nil
}

// archiveSum returns the SHA-256 the signed sums give to the archive of a
// version. Sums the key did not sign are refused, and so are sums that name
// anything but that archive: the signed sums of an older release, served in
// the place of a newer one, would bring the older release back.
func archiveSum(key ed25519.PublicKey, sums, signature []byte, version string) ([]byte, error) {
	if len(signature) != ed25519.SignatureSize || !ed25519.Verify(key, sums, signature) {
		return nil, errors.New("the sums of the release are not signed by the key of the releases")
	}
	line, ok := strings.CutSuffix(string(sums), "\n")
	sum, name, found := strings.Cut(line, "  ")
	if !ok || !found || strings.Contains(name, "\n") {
		return nil, errors.New("the signed sums do not hold one archive")
	}
	if name != archiveName(version) {
		return nil, fmt.Errorf("the signed sums are those of %q, not of %s", name, archiveName(version))
	}
	digest, err := hex.DecodeString(sum)
	if err != nil || len(digest) != sha256.Size {
		return nil, errors.New("the signed sums do not hold a SHA-256")
	}
	return digest, nil
}
