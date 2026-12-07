// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
// Copyright (C) 2025 Sumner Evans
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package linkedingo

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	utls "github.com/refraction-networking/utls"
)

// newDefaultTransport picks the transport the client uses. uTLS is on by default
// because LinkedIn rejects sessions replayed through Go's stock TLS stack; set
// MAUTRIX_LINKEDIN_UTLS=0 to fall back to crypto/tls for comparison.
func newDefaultTransport() *http.Transport {
	if os.Getenv("MAUTRIX_LINKEDIN_UTLS") == "0" {
		return &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	return NewChromeTransport()
}

// NewChromeTransport returns an HTTP transport whose TLS ClientHello mimics a
// real Chrome browser.
//
// Why this exists: LinkedIn binds a session to the client that created it. A
// session exported from Chrome, when replayed through Go's stock crypto/tls
// ClientHello, is rejected with 403 (CSRF check failed) even though the cookie
// values are correct. Presenting Chrome's fingerprint makes the replay look like
// the browser it came from.
func NewChromeTransport() *http.Transport {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          24,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   20 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		raw, err := dialDirectOrViaProxy(ctx, addr)
		if err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			_ = raw.Close()
			return nil, err
		}
		cfg := &utls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
		uconn := utls.UClient(raw, cfg, utls.HelloChrome_Auto)
		if err := uconn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return uconn, nil
	}
	return tr
}

// NewChromeTransportWithProxy is NewChromeTransport with a fixed HTTP proxy.
//
// Why not just use the environment: a single process hosts multiple LinkedIn
// accounts (Geeksend omni), each bound to its own egress IP. HTTPS_PROXY can
// only hold one global value, so every account would share one exit IP and get
// correlated. DialTLSContext bypasses http.Transport's proxy handling, hence the
// CONNECT tunnel is established here with the explicit proxy URL.
//
// proxyURL may be nil, in which case this is identical to NewChromeTransport.
func NewChromeTransportWithProxy(proxyURL *url.URL) *http.Transport {
	tr := NewChromeTransport()
	if proxyURL == nil {
		return tr
	}
	tr.Proxy = http.ProxyURL(proxyURL)
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		raw, err := dialOrViaProxy(ctx, addr, proxyURL)
		if err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			_ = raw.Close()
			return nil, err
		}
		cfg := &utls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
		uconn := utls.UClient(raw, cfg, utls.HelloChrome_Auto)
		if err := uconn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return uconn, nil
	}
	return tr
}

// dialDirectOrViaProxy opens a TCP connection to addr, tunnelling through the
// environment-configured HTTP proxy when one applies. DialTLSContext bypasses
// http.Transport's own proxy handling, so the CONNECT handshake is done here.
func dialDirectOrViaProxy(ctx context.Context, addr string) (net.Conn, error) {
	return dialOrViaProxy(ctx, addr, nil)
}

// dialOrViaProxy connects to addr, through the given proxy when non-nil,
// otherwise through the environment-configured one (if any).
func dialOrViaProxy(ctx context.Context, addr string, explicit *url.URL) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 20 * time.Second}
	proxyURL := explicit
	if proxyURL == nil {
		reqURL := &url.URL{Scheme: "https", Host: addr}
		var err error
		proxyURL, err = http.ProxyFromEnvironment(&http.Request{URL: reqURL})
		if err != nil || proxyURL == nil {
			return dialer.DialContext(ctx, "tcp", addr)
		}
	}

	conn, err := dialer.DialContext(ctx, "tcp", proxyURL.Host)
	if err != nil {
		return nil, err
	}

	var authHeader string
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		credential := base64.StdEncoding.EncodeToString(
			[]byte(proxyURL.User.Username() + ":" + password))
		authHeader = "Proxy-Authorization: Basic " + credential + "\r\n"
	}
	connectReq := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", addr, addr, authHeader)
	if _, err = conn.Write([]byte(connectReq)); err != nil {
		_ = conn.Close()
		return nil, err
	}

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy CONNECT to %s failed: %s", addr, resp.Status)
	}
	return conn, nil
}
