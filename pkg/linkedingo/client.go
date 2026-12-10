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
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/random"
)

const BrowserName = "Chrome"
const ChromeVersion = "131"
const ChromeFullVersion = "131.0.6778.33"
const UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + ChromeFullVersion + " Safari/537.36"
const SecCHUserAgent = `"Chromium";v="` + ChromeVersion + `", "Google Chrome";v="` + ChromeVersion + `", "Not-A.Brand";v="99"`
// 与服务器端登录用的浏览器保持一致（Windows + Chrome），
// 否则 sec-ch-ua-platform / UA 与登录时的指纹不同，Voyager 直接 401。
const OSName = "Windows"
const SecCHPlatform = `"` + OSName + `"`
const SecCHMobile = "?0"
const SecCHPrefersColorScheme = "light"

// ServiceVersion is reported in the x-li-track header. It gates server-side
// feature flags, so keep it aligned with the web client build captured from a
// real browser (1.13.48772 at the time of writing).
const ServiceVersion = "1.13.48772"
const defaultXLiTrack = `{"clientVersion":"` + ServiceVersion + `","mpVersion":"` + ServiceVersion + `","osName":"web","deviceFormFactor":"DESKTOP","mpName":"voyager-web","displayDensity":1,"displayWidth":1920,"displayHeight":1080}`

var defaultBrowserHeaders = http.Header{
	"User-Agent":                  {UserAgent},
	"Sec-Ch-Ua":                   {SecCHUserAgent},
	"Sec-Ch-Ua-Platform":          {SecCHPlatform},
	"Sec-Ch-Ua-Mobile":            {SecCHMobile},
	"Sec-Ch-Prefers-Color-Scheme": {SecCHPrefersColorScheme},
}

type Client struct {
	http           *http.Client
	browserHeaders http.Header
	jar            *StringCookieJar
	userEntityURN  URN

	realtimeSessionID uuid.UUID
	realtimeCancelFn  context.CancelFunc
	realtimeWaitGroup sync.WaitGroup

	handlers  Handlers
	loggedOut atomic.Bool

	pageInstance   string
	xLITrack       string
	serviceVersion string

	conversationsSyncToken string
}

func NewClient(ctx context.Context, userEntityURN URN, jar *StringCookieJar, pageInstance, xLiTrack, conversationsSyncToken string, handlers Handlers) *Client {
	log := zerolog.Ctx(ctx)
	if xLiTrack == "" {
		log.Warn().Msg("x-li-track is empty, using default")
		xLiTrack = defaultXLiTrack
	}
	if pageInstance == "" {
		log.Warn().Msg("pageInstance is empty, using default")
		// Matches the page the web client reports while a conversation is open.
		// The older "messaging_thread" value is what the retired UI used.
		pageInstance = "urn:li:page:d_flagship3_messaging_conversation_detail;" + uuid.NewString()
	}

	trackingData := map[string]any{}
	if err := json.Unmarshal([]byte(xLiTrack), &trackingData); err != nil {
		log.Warn().Err(err).Msg("failed to parse x-li-track")
	}
	serviceVersion, _ := trackingData["mpVersion"].(string)
	if serviceVersion == "" {
		log.Warn().Msg("mpVersion is empty, using default")
		serviceVersion = ServiceVersion
	}

	// Possible workaround for a/b testing where the frontend appears to be a completely different version
	mpName, _ := trackingData["mpName"].(string)
	if mpName != "voyager-web" {
		log.Warn().Msg("mpName is not voyager-web, using default xLiTrack")
		xLiTrack = defaultXLiTrack
		pageInstance = "urn:li:page:d_flagship3_messaging_conversation_detail;" + base64.StdEncoding.EncodeToString(random.Bytes(16))
	}

	cli := &Client{
		browserHeaders:         defaultBrowserHeaders.Clone(),
		userEntityURN:          userEntityURN,
		jar:                    jar,
		pageInstance:           pageInstance,
		xLITrack:               xLiTrack,
		serviceVersion:         serviceVersion,
		realtimeSessionID:      uuid.New(),
		handlers:               handlers,
		conversationsSyncToken: conversationsSyncToken,
	}
	cli.http = &http.Client{
		Transport:     newDefaultTransport(),
		Jar:           jar,
		CheckRedirect: cli.checkHTTPRedirect,
	}
	return cli
}

func (c *Client) IsLoggedIn() bool {
	return !c.loggedOut.Load() && c.jar.GetCookie(LinkedInCookieJSESSIONID) != ""
}

func (c *Client) onAuthRejected(ctx context.Context, err error) {
	if c.loggedOut.CompareAndSwap(false, true) {
		c.handlers.onBadCredentials(ctx, err)
	}
}

func (c *Client) SetBrowserHeaders(headers http.Header) {
	if headers.Get("User-Agent") != "" {
		c.browserHeaders = headers.Clone()
	}
}

// SetProxyURL routes every request of this client through the given HTTP proxy.
//
// Needed by multi-account hosts (Geeksend omni): one process holds many LinkedIn
// accounts, each bound to its own egress IP. Environment variables can only carry
// one global proxy, which would put every account on the same exit IP and get
// them correlated. Empty string keeps the default (environment proxy).
func (c *Client) SetProxyURL(rawProxy string) error {
	if rawProxy == "" {
		return nil
	}
	u, err := url.Parse(rawProxy)
	if err != nil {
		return fmt.Errorf("invalid proxy url: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid proxy url %q: want scheme://host:port", rawProxy)
	}
	if os.Getenv("MAUTRIX_LINKEDIN_UTLS") == "0" {
		c.http.Transport = &http.Transport{Proxy: http.ProxyURL(u)}
		return nil
	}
	c.http.Transport = NewChromeTransportWithProxy(u)
	return nil
}

// SetSelfURN records the logged-in account's entity URN.
//
// Needed when the client is built before the identity is known: a cookie-login
// flow creates the client first and only learns "who am I" from GetCurrentUserProfile.
// Every messaging endpoint (conversations, send, realtime) signs its requests with
// mailboxUrn derived from this field, so leaving it empty silently breaks them.
func (c *Client) SetSelfURN(urn URN) {
	c.userEntityURN = urn
}

type Handlers struct {
	Heartbeat              func(context.Context)
	ClientConnection       func(context.Context, *ClientConnection)
	TransientDisconnect    func(context.Context, error)
	BadCredentials         func(context.Context, error)
	DecoratedEvent         func(context.Context, *DecoratedEvent)
	ConversationsSyncToken func(context.Context, string)
}

func (h Handlers) onHeartbeat(ctx context.Context) {
	if h.Heartbeat != nil {
		h.Heartbeat(ctx)
	}
}

func (h Handlers) onClientConnection(ctx context.Context, conn *ClientConnection) {
	if h.ClientConnection != nil {
		h.ClientConnection(ctx, conn)
	}
}

func (h Handlers) onTransientDisconnect(ctx context.Context, err error) {
	if h.TransientDisconnect != nil {
		h.TransientDisconnect(ctx, err)
	}
}

func (h Handlers) onBadCredentials(ctx context.Context, err error) {
	if h.BadCredentials != nil {
		h.BadCredentials(ctx, err)
	}
}

func (h Handlers) onDecoratedEvent(ctx context.Context, decoratedEvent *DecoratedEvent) {
	if h.DecoratedEvent != nil {
		h.DecoratedEvent(ctx, decoratedEvent)
	}
}

func (h Handlers) onConversationsSyncToken(ctx context.Context, conversationsSyncToken string) {
	if h.ConversationsSyncToken != nil {
		h.ConversationsSyncToken(ctx, conversationsSyncToken)
	}
}
