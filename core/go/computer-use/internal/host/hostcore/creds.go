// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hostcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultHostVersion   = "0.1.0"
	defaultPairPollWait  = 500 * time.Millisecond
	maxPairHTTPBodyBytes = 64 << 10
)

// Creds stores paired host HMAC authentication material on disk (mode 0600).
type Creds struct {
	HostID    string `json:"host_id"`
	Secret    string `json:"secret"`
	ServerURL string `json:"server_url"`
	HostName  string `json:"host_name,omitempty"`
}

// LoadCreds reads and validates host credentials from path.
func LoadCreds(path string) (Creds, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Creds{}, err
	}
	var c Creds
	if err := json.Unmarshal(data, &c); err != nil {
		return Creds{}, fmt.Errorf("parse credential: %w", err)
	}
	if c.HostID == "" || c.Secret == "" {
		return Creds{}, errors.New("incomplete credential file")
	}
	c.ServerURL = strings.TrimRight(strings.TrimSpace(c.ServerURL), "/")
	return c, nil
}

// SaveCreds atomically writes creds to path with strict 0600 file permissions.
func SaveCreds(path string, creds Creds) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	creds.ServerURL = strings.TrimRight(strings.TrimSpace(creds.ServerURL), "/")
	raw, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".host_cred-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp credential: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod credential: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write credential: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync credential: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close credential: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename credential: %w", err)
	}
	cleanup = false
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chmod credential: %w", err)
	}
	return nil
}

// IsLoopbackURL reports whether raw targets localhost or a loopback IP address.
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type pairConfig struct {
	autoApproveLocal bool
	pollInterval     time.Duration
	version          string
}

// PairOption configures optional PairWithServer behavior.
type PairOption func(*pairConfig)

// WithAutoApproveLocal enables automatic POST /api/pair/approve when serverURL
// resolves to a loopback address (used by local sandboxes and tests).
func WithAutoApproveLocal(enabled bool) PairOption {
	return func(c *pairConfig) {
		c.autoApproveLocal = enabled
	}
}

// WithPollInterval overrides the polling cadence for /api/pair/poll/{id}.
func WithPollInterval(d time.Duration) PairOption {
	return func(c *pairConfig) {
		if d > 0 {
			c.pollInterval = d
		}
	}
}

// WithHostVersion sets the host version reported in /api/pair/start.
func WithHostVersion(version string) PairOption {
	return func(c *pairConfig) {
		if strings.TrimSpace(version) != "" {
			c.version = version
		}
	}
}

// PairWithServer executes the 6-digit ADK Computer Use pairing handshake against
// /api/pair/start and /api/pair/poll/{id} (with /api/pair/status fallback),
// invoking onCode once the 6-digit pairing code is issued.
func PairWithServer(
	ctx context.Context,
	client *http.Client,
	serverURL, hostName, platform string,
	onCode func(code string),
	opts ...PairOption,
) (Creds, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if baseURL == "" {
		return Creds{}, errors.New("serverURL is required for pairing")
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	cfg := pairConfig{
		pollInterval: defaultPairPollWait,
		version:      defaultHostVersion,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	payload, err := json.Marshal(map[string]string{
		"device_name": hostName,
		"host_name":   hostName,
		"platform":    platform,
		"version":     cfg.version,
	})
	if err != nil {
		return Creds{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/pair/start", bytes.NewReader(payload))
	if err != nil {
		return Creds{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return Creds{}, fmt.Errorf("pair start request: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxPairHTTPBodyBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		return Creds{}, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Creds{}, fmt.Errorf("pair start failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var startResp struct {
		PairID string `json:"pair_id"`
		Code   string `json:"code"`
	}
	if err := json.Unmarshal(body, &startResp); err != nil || startResp.PairID == "" || startResp.Code == "" {
		return Creds{}, fmt.Errorf("invalid pair start response: %s", strings.TrimSpace(string(body)))
	}

	if onCode != nil {
		onCode(startResp.Code)
	}

	if cfg.autoApproveLocal && IsLoopbackURL(baseURL) {
		if err := approveLocalPair(ctx, client, baseURL, startResp.PairID, startResp.Code); err != nil {
			return Creds{}, fmt.Errorf("auto-approve local pairing: %w", err)
		}
	}

	return pollPairing(ctx, client, baseURL, hostName, startResp.PairID, cfg.pollInterval)
}

func readLocalAdminToken() string {
	if tok := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_ADMIN_TOKEN")); tok != "" {
		return tok
	}
	var dataDir string
	if d := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DATA_DIR")); d != "" {
		dataDir = d
	} else if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		dataDir = filepath.Join(xdg, "adk-computer-use")
	} else if home, err := os.UserHomeDir(); err == nil && home != "" {
		dataDir = filepath.Join(home, ".local", "share", "adk-computer-use")
	}
	if dataDir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, "admin_token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func approveLocalPair(ctx context.Context, client *http.Client, baseURL, pairID, code string) error {
	payload, _ := json.Marshal(map[string]string{
		"pair_id": pairID,
		"code":    code,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/pair/approve", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := readLocalAdminToken(); tok != "" {
		req.Header.Set("X-ADK-CU-Admin-Token", tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxPairHTTPBodyBytes))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("approve status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func pollPairing(
	ctx context.Context,
	client *http.Client,
	baseURL, hostName, pairID string,
	pollInterval time.Duration,
) (Creds, error) {
	pollURL := baseURL + "/api/pair/poll/" + url.PathEscape(pairID)
	statusURL := baseURL + "/api/pair/status?pair_id=" + url.QueryEscape(pairID)
	useFallback := false

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		target := pollURL
		if useFallback {
			target = statusURL
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return Creds{}, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return Creds{}, fmt.Errorf("pair poll: %w", err)
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxPairHTTPBodyBytes))
		_ = resp.Body.Close()

		if (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) && !useFallback {
			useFallback = true
			continue
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			return Creds{}, errors.New("pairing session expired")
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var poll struct {
				Status string `json:"status"`
				HostID string `json:"host_id"`
				Secret string `json:"secret"`
				Token  string `json:"token"`
			}
			if err := json.Unmarshal(data, &poll); err == nil {
				secret := poll.Secret
				if secret == "" {
					secret = poll.Token
				}
				switch poll.Status {
				case "paired", "approved":
					if poll.HostID != "" && secret != "" {
						return Creds{
							HostID:    poll.HostID,
							Secret:    secret,
							ServerURL: baseURL,
							HostName:  hostName,
						}, nil
					}
				case "expired", "rejected":
					return Creds{}, fmt.Errorf("pairing %s", poll.Status)
				}
			}
		}

		select {
		case <-ctx.Done():
			return Creds{}, ctx.Err()
		case <-ticker.C:
		}
	}
}
