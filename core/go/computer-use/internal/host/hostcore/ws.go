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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

const (
	wsReadLimitBytes = 1 << 20
	wsAuthTimeout    = 10 * time.Second
)

// ErrAuthRejected is returned when the ADK Computer Use server rejects a host's HMAC
// challenge response with auth_error.
var ErrAuthRejected = errors.New("host authentication rejected")

// HTTPToWSURL converts an HTTP(S) server base URL and endpoint path (e.g.
// "/host" or "/frames") into its corresponding ws(s):// WebSocket URL.
func HTTPToWSURL(serverURL, path string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil {
		return "", err
	}
	if u.Host == "" {
		return "", fmt.Errorf("missing host in server URL %q", serverURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("unsupported URL scheme %q in server URL %q", u.Scheme, serverURL)
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// DialAuthenticatedWS connects to wsURL, sends the hello handshake message,
// signs the server's HMAC-SHA256 challenge via protocol.SignChallenge, and
// returns the authenticated connection once auth_ok is received.
func DialAuthenticatedWS(
	ctx context.Context,
	wsURL string,
	creds Creds,
	hello map[string]any,
) (*websocket.Conn, error) {
	conn, _, err := DialAuthenticatedWSWithAuthOK(ctx, wsURL, creds, hello)
	return conn, err
}

// DialAuthenticatedWSWithAuthOK connects and authenticates like
// DialAuthenticatedWS, also returning the parsed auth_ok payload so callers can
// inspect negotiated server capabilities (such as "frame_hash").
func DialAuthenticatedWSWithAuthOK(
	ctx context.Context,
	wsURL string,
	creds Creds,
	hello map[string]any,
) (*websocket.Conn, map[string]any, error) {
	opts := &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-ADK-CU-Host-Id": []string{creds.HostID},
		},
	}
	conn, _, err := websocket.Dial(ctx, wsURL, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("dial %s: %w", wsURL, err)
	}
	conn.SetReadLimit(wsReadLimitBytes)

	helloMsg := make(map[string]any, len(hello)+2)
	for k, v := range hello {
		helloMsg[k] = v
	}
	if _, ok := helloMsg["type"]; !ok {
		helloMsg["type"] = "hello"
	}
	if _, ok := helloMsg["host_id"]; !ok {
		helloMsg["host_id"] = creds.HostID
	}

	authCtx, cancel := context.WithTimeout(ctx, wsAuthTimeout)
	defer cancel()

	if err := writeWSJSON(authCtx, conn, helloMsg); err != nil {
		_ = conn.CloseNow()
		return nil, nil, err
	}

	for {
		_, data, err := conn.Read(authCtx)
		if err != nil {
			_ = conn.CloseNow()
			return nil, nil, fmt.Errorf("auth read %s: %w", wsURL, err)
		}
		var env map[string]any
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		switch env["type"] {
		case "challenge":
			nonce, _ := env["challenge"].(string)
			if nonce == "" {
				nonce, _ = env["nonce"].(string)
			}
			nonce = strings.TrimSpace(nonce)
			if nonce == "" {
				_ = conn.CloseNow()
				return nil, nil, errors.New("server sent empty authentication challenge nonce")
			}
			sig := protocol.SignChallenge(creds.HostID, creds.Secret, nonce)
			if err := writeWSJSON(authCtx, conn, map[string]any{
				"type":      "auth",
				"host_id":   creds.HostID,
				"signature": sig,
			}); err != nil {
				_ = conn.CloseNow()
				return nil, nil, err
			}
		case "auth_ok":
			return conn, env, nil
		case "auth_error":
			_ = conn.CloseNow()
			return nil, nil, ErrAuthRejected
		}
	}
}

func writeWSJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, b)
}
