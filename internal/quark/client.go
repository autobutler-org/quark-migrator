package quark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrUnauthorized is returned on HTTP 401 responses; callers treat it as a global error.
var ErrUnauthorized = errors.New("unauthorized: session token expired or revoked; run 'quark-migrator login' again")

// ErrNotFound is returned when Quark answers HTTP 404 for a file or resource.
var ErrNotFound = errors.New("not found")

// ErrUnsupported is returned when Quark answers HTTP 404 or 405 for an optional endpoint.
var ErrUnsupported = errors.New("endpoint not supported by this Quark version")

// Device represents a storage device reported by GET /api/v0/storage/devices/status.
type Device struct {
	Serial         string `json:"serial"`
	Name           string `json:"name"`
	Filesystem     string `json:"filesystem"`
	AvailableBytes int64  `json:"availableBytes"`
	TotalBytes     int64  `json:"totalBytes"`
	IsInternal     bool   `json:"isInternal"`
}

// FileEntry represents a file or directory returned by folder listing or stat.
type FileEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	IsDir bool   `json:"isDir"`
}

// Client talks to a Quark server's /api/v0 HTTP API.
type Client struct {
	Host       string
	Token      string
	HTTPClient *http.Client
}

// NewClient creates a Quark API client configured with TLS pinning when pin is provided.
func NewClient(host, token, pinnedSHA256 string, onFirstUse PinObserver) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = PinnedTLSConfig(pinnedSHA256, onFirstUse)
	return &Client{
		Host:  strings.TrimRight(host, "/"),
		Token: token,
		HTTPClient: &http.Client{
			Transport: tr,
		},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c *Client) newRequest(ctx context.Context, method, apiPath string, query url.Values, body io.Reader) (*http.Request, error) {
	u := strings.TrimRight(c.Host, "/") + apiPath
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	return req, nil
}

func checkStatus(resp *http.Response) error {
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode == http.StatusNotFound {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%w: %s", ErrNotFound, strings.TrimSpace(string(msg)))
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("quark API %s %s: HTTP %d: %s", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, strings.TrimSpace(string(msg)))
}

// FetchSalt retrieves the per-account base64 Argon2id salt from GET /api/v0/auth/salt.
func (c *Client) FetchSalt(ctx context.Context, username string) (string, error) {
	q := url.Values{}
	if username != "" {
		q.Set("username", username)
	}
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v0/auth/salt", q, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return "", err
	}
	var payload struct {
		Salt string `json:"salt"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode salt response: %w", err)
	}
	if payload.Salt == "" {
		return "", errors.New("empty salt returned by Quark")
	}
	return payload.Salt, nil
}

// Login exchanges username and derived authKey for a session token via POST /api/v0/auth/login.
func (c *Client) Login(ctx context.Context, username, authKey string) (string, error) {
	body, err := json.Marshal(map[string]string{
		"username": username,
		"password": authKey,
	})
	if err != nil {
		return "", err
	}
	req, err := c.newRequest(ctx, http.MethodPost, "/api/v0/auth/login", nil, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return "", err
	}
	var payload struct {
		Token        string `json:"token"`
		SessionToken string `json:"sessionToken"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode login response: %w", err)
	}
	tok := payload.Token
	if tok == "" {
		tok = payload.SessionToken
	}
	if tok == "" {
		return "", errors.New("login succeeded but response contained no session token")
	}
	return tok, nil
}

// DeviceStatus queries GET /api/v0/storage/devices/status.
func (c *Client) DeviceStatus(ctx context.Context) ([]Device, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v0/storage/devices/status", nil, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	var payload struct {
		Devices []Device `json:"devices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode device status: %w", err)
	}
	return payload.Devices, nil
}

// ListFolder lists entries in folderPath on the optional drive serial.
func (c *Client) ListFolder(ctx context.Context, folderPath, serial string) ([]FileEntry, error) {
	q := url.Values{}
	if folderPath != "" {
		q.Set("path", folderPath)
	}
	if serial != "" {
		q.Set("serial", serial)
	}
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v0/files", q, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	var payload struct {
		Files []FileEntry `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode folder listing: %w", err)
	}
	return payload.Files, nil
}

// StatFile retrieves metadata for filePath on the optional drive serial.
func (c *Client) StatFile(ctx context.Context, filePath, serial string) (FileEntry, error) {
	q := url.Values{}
	q.Set("path", filePath)
	if serial != "" {
		q.Set("serial", serial)
	}
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v0/files/stat", q, nil)
	if err != nil {
		return FileEntry{}, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return FileEntry{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return FileEntry{}, err
	}
	var entry FileEntry
	if err := json.NewDecoder(resp.Body).Decode(&entry); err != nil {
		return FileEntry{}, fmt.Errorf("decode stat response: %w", err)
	}
	return entry, nil
}

// DownloadFile opens a streaming download for filePath on the optional drive serial.
// Callers must close the returned io.ReadCloser.
func (c *Client) DownloadFile(ctx context.Context, filePath, serial string) (io.ReadCloser, error) {
	q := url.Values{}
	q.Set("path", filePath)
	if serial != "" {
		q.Set("serial", serial)
	}
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v0/files/download", q, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(resp); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return resp.Body, nil
}

// SetModTime sets the modification time of filePath on the optional drive serial.
// Returns ErrUnsupported when Quark answers 404 or 405.
func (c *Client) SetModTime(ctx context.Context, filePath, serial string, modTime time.Time) error {
	body, err := json.Marshal(map[string]any{
		"path":    filePath,
		"serial":  serial,
		"modTime": modTime.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	req, err := c.newRequest(ctx, http.MethodPut, "/api/v0/files/modified-time", nil, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return ErrUnsupported
	}
	return checkStatus(resp)
}
