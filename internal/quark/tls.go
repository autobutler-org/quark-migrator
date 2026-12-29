package quark

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// ErrCertMismatch is returned when the server's leaf certificate does not match the pinned SHA-256.
var ErrCertMismatch = errors.New("TLS certificate fingerprint mismatch")

// ErrCertRejected is returned when the user declines to trust a certificate on first use.
var ErrCertRejected = errors.New("TLS certificate rejected by user")

// CertFingerprint returns the SHA-256 fingerprint of cert as uppercase hex.
func CertFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// FormatFingerprint formats a 64-char hex SHA-256 fingerprint with colons for display.
func FormatFingerprint(hexFP string) string {
	upper := strings.ToUpper(strings.ReplaceAll(hexFP, ":", ""))
	var parts []string
	for i := 0; i < len(upper); i += 2 {
		end := i + 2
		if end > len(upper) {
			end = len(upper)
		}
		parts = append(parts, upper[i:end])
	}
	return strings.Join(parts, ":")
}

// PinObserver receives the confirmed fingerprint on first use.
type PinObserver func(fingerprint string) (bool, error)

// PinnedTLSConfig returns a tls.Config that authenticates the server exclusively by its
// leaf certificate's SHA-256 fingerprint rather than the system trust store.
// When pinnedSHA256 is empty, onFirstUse is called to confirm trusting the certificate.
func PinnedTLSConfig(pinnedSHA256 string, onFirstUse PinObserver) *tls.Config {
	want := strings.ToUpper(strings.ReplaceAll(pinnedSHA256, ":", ""))
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		// System root verification is intentionally bypassed because Quark uses a self-signed
		// certificate; VerifyPeerCertificate enforces exact leaf-certificate SHA-256 pinning.
		InsecureSkipVerify: true, //nolint:gosec // Intentional TOFU/pinning for self-signed Quark cert.
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return fmt.Errorf("%w: server presented no certificate", ErrCertMismatch)
			}
			cert, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return fmt.Errorf("parse server certificate: %w", err)
			}
			got := CertFingerprint(cert)
			if want == "" {
				if onFirstUse == nil {
					return fmt.Errorf("%w: no pin configured and no confirmation callback provided", ErrCertRejected)
				}
				ok, err := onFirstUse(got)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("%w: fingerprint %s not trusted", ErrCertRejected, FormatFingerprint(got))
				}
				want = got
				return nil
			}
			if got != want {
				return fmt.Errorf(
					"%w: server presented %s, expected %s; if you replaced your Quark certificate, run 'quark-migrator login --repin'",
					ErrCertMismatch, FormatFingerprint(got), FormatFingerprint(want),
				)
			}
			return nil
		},
	}
}
