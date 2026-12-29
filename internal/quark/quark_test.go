package quark

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestDeriveAuthKey_MatchesQuark pins DeriveAuthKey to Quark's TestDeriveKey_MatchesTheApp vector.
func TestDeriveAuthKey_MatchesQuark(t *testing.T) {
	t.Parallel()

	salt := base64.StdEncoding.EncodeToString([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
	got, err := DeriveAuthKey("correct horse battery staple", salt)
	if err != nil {
		t.Fatalf("DeriveAuthKey error: %v", err)
	}
	const want = "zNR6rA8kTcAq8wwj0fjQh9lSZ0A3+VNjah0pZEMf7XU="
	if got != want {
		t.Fatalf("DeriveAuthKey = %q, want %q", got, want)
	}

	for _, bad := range []string{"", "not-base64!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := DeriveAuthKey("pw", bad); err == nil {
			t.Errorf("DeriveAuthKey with bad salt %q returned nil error", bad)
		}
	}
}

func TestCredentialsFilePermissionsAndNoSecretLeak(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	const secretPassword = "super-secret-password-never-save"
	const secretKey = "derived-key-never-save"
	creds := Credentials{
		Host:       "https://quark.local",
		Username:   "alice",
		Token:      "tok_abc123",
		CertSHA256: "DEADBEEF",
	}
	if err := SaveCredentials(dir, creds); err != nil {
		t.Fatal(err)
	}

	p := filepath.Join(dir, credsFile)
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file mode = %o, want 0600", info.Mode().Perm())
	}

	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secretPassword) || strings.Contains(string(raw), secretKey) {
		t.Fatalf("credentials file leaked password or derived key")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != credsFile {
		t.Fatalf("unexpected files in config dir: %+v", entries)
	}

	loaded, err := LoadCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded != creds {
		t.Fatalf("loaded = %+v, want %+v", loaded, creds)
	}
}

func TestTLSPinning(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"devices":[]}`))
	}))
	defer srv.Close()

	leaf, err := x509.ParseCertificate(srv.TLS.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	serverFP := CertFingerprint(leaf)

	ctx := context.Background()

	// 1. First use: confirmed -> succeeds and captures fingerprint.
	var captured string
	c1 := NewClient(srv.URL, "tok", "", func(fp string) (bool, error) {
		captured = fp
		return true, nil
	})
	if _, err := c1.DeviceStatus(ctx); err != nil {
		t.Fatalf("first-use confirm failed: %v", err)
	}
	if captured != serverFP {
		t.Fatalf("captured fingerprint = %q, want %q", captured, serverFP)
	}

	// 2. First use: declined -> ErrCertRejected.
	cDecline := NewClient(srv.URL, "tok", "", func(string) (bool, error) {
		return false, nil
	})
	if _, err := cDecline.DeviceStatus(ctx); !errors.Is(err, ErrCertRejected) {
		t.Fatalf("declined cert err = %v, want ErrCertRejected", err)
	}

	// 3. Matching pin -> accepted without calling onFirstUse.
	cMatch := NewClient(srv.URL, "tok", serverFP, nil)
	if _, err := cMatch.DeviceStatus(ctx); err != nil {
		t.Fatalf("matching pin failed: %v", err)
	}

	// 4. Mismatched pin -> ErrCertMismatch with --repin hint.
	cMismatch := NewClient(srv.URL, "tok", strings.Repeat("00", 32), nil)
	_, err = cMismatch.DeviceStatus(ctx)
	if !errors.Is(err, ErrCertMismatch) {
		t.Fatalf("mismatched pin err = %v, want ErrCertMismatch", err)
	}
	if !strings.Contains(err.Error(), "login --repin") {
		t.Fatalf("mismatch error missing repin hint: %v", err)
	}
}

func TestClientEndpointsAndAuthHeader(t *testing.T) {
	t.Parallel()

	const wantToken = "session-token-xyz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v0/auth/salt" {
			_ = json.NewEncoder(w).Encode(map[string]string{"salt": "AAECAwQFBgcICQoLDA0ODw=="})
			return
		}
		if r.URL.Path == "/api/v0/auth/login" {
			_ = json.NewEncoder(w).Encode(map[string]string{"token": wantToken})
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v0/storage/devices/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"devices": []Device{{Serial: "USB1", Filesystem: "exfat", AvailableBytes: 999}},
			})
		case "/api/v0/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []FileEntry{{Name: "a.txt", Path: "/Google Drive/a.txt", Size: 5}},
			})
		case "/api/v0/files/stat":
			_ = json.NewEncoder(w).Encode(FileEntry{Name: "a.txt", Path: "/Google Drive/a.txt", Size: 5})
		case "/api/v0/files/download":
			_, _ = w.Write([]byte("hello"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	c := &Client{Host: srv.URL, Token: wantToken, HTTPClient: srv.Client()}

	devs, err := c.DeviceStatus(ctx)
	if err != nil || len(devs) != 1 || devs[0].Serial != "USB1" {
		t.Fatalf("DeviceStatus = (%+v, %v)", devs, err)
	}

	files, err := c.ListFolder(ctx, "/Google Drive", "USB1")
	if err != nil || len(files) != 1 || files[0].Name != "a.txt" {
		t.Fatalf("ListFolder = (%+v, %v)", files, err)
	}

	st, err := c.StatFile(ctx, "/Google Drive/a.txt", "USB1")
	if err != nil || st.Size != 5 {
		t.Fatalf("StatFile = (%+v, %v)", st, err)
	}

	rc, err := c.DownloadFile(ctx, "/Google Drive/a.txt", "USB1")
	if err != nil {
		t.Fatalf("DownloadFile error: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(data) != "hello" {
		t.Fatalf("DownloadFile body = (%q, %v)", string(data), err)
	}

	// Expired/wrong token -> ErrUnauthorized.
	badClient := &Client{Host: srv.URL, Token: "expired", HTTPClient: srv.Client()}
	if _, err := badClient.DeviceStatus(ctx); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("401 err = %v, want ErrUnauthorized", err)
	}
}
