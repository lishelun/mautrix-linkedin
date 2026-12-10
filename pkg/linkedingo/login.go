// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
// Copyright (C) 2026 Nick Mills-Barrett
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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exerrors"
)

type PasswordLoginErrorKind string

const (
	PasswordLoginUnavailable  PasswordLoginErrorKind = "unavailable"
	PasswordLoginRateLimited  PasswordLoginErrorKind = "rate_limited"
	PasswordLoginBlocked      PasswordLoginErrorKind = "blocked"
	PasswordLoginUnsupported  PasswordLoginErrorKind = "unsupported_bootstrap"
	PasswordLoginRejected     PasswordLoginErrorKind = "rejected"
	PasswordLoginChallenge    PasswordLoginErrorKind = "challenge"
	PasswordLoginBadResponse  PasswordLoginErrorKind = "bad_response"
	PasswordLoginRegionLocked PasswordLoginErrorKind = "region_locked"
)

type PasswordLoginError struct {
	Kind       PasswordLoginErrorKind
	Stage      string
	Status     int
	// Dump 排障落盘文件路径（bootstrap / completion 阶段的原始响应）。
	// 写进错误串里，日志一眼能看到去哪找原文，不用再猜「无头无尾」。
	Dump       string
	checkpoint *PasswordCheckpoint
}

func (e *PasswordLoginError) Checkpoint() *PasswordCheckpoint {
	return e.checkpoint
}

func (e *PasswordLoginError) Error() string {
	msg := fmt.Sprintf("LinkedIn password login: %s at %s (HTTP %d)", e.Kind, e.Stage, e.Status)
	if e.Dump != "" {
		msg += " dump=" + e.Dump
	}
	return msg
}

type PasswordLoginSession struct {
	Cookies        *StringCookieJar
	BrowserHeaders http.Header
}

type PasswordLoginClient struct {
	LogRedactedLoginResponses bool

	http    *http.Client
	jar     *StringCookieJar
	headers http.Header
	baseURL string

	appChallengeCompletion map[string]any
	// authBody 上一次 login.authenticate 的请求体。
	// SDUI 验证码的兜底路子要靠它：浏览器里用户过完 captcha 后，页面就是把
	// 同一个 authenticate 请求再发一次、payload 里多一个 captchaUserResponseToken。
	authBody []byte
	// bootstrapHeaders 登录页响应头（含 X-Li-Application-Version 等）。
	// rscHeaders() 全靠它拼认证头；兜底重发 authenticate 时没有它就会
	// 直接返回 nil → unsupported_bootstrap at bootstrap_headers（实测）。
	bootstrapHeaders http.Header
}

// Cookies exposes the jar this login flow is using.
//
// Needed by browser-assisted checkpoints: when a challenge (reCAPTCHA / device
// confirmation) can only be solved in a real browser, that browser must present
// the **same session cookies** as the HTTP client — otherwise the checkpoint page
// sees an unauthenticated visitor and bounces to /login. Purely additive: the
// bridge's own flow never needs it.
func (c *PasswordLoginClient) Cookies() *StringCookieJar {
	if c == nil {
		return nil
	}
	return c.jar
}

func NewPasswordLoginClient(client *http.Client) *PasswordLoginClient {
	if client == nil {
		client = &http.Client{Transport: http.DefaultTransport}
	}
	cloned := *client
	cloned.Timeout = 45 * time.Second
	jar := NewEmptyStringCookieJar()
	cloned.Jar = jar
	// Redirects are handled explicitly everywhere
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &PasswordLoginClient{
		http:    &cloned,
		jar:     jar,
		headers: defaultBrowserHeaders.Clone(),
		baseURL: "https://www.linkedin.com",
	}
}

const maxLoginResponseBytes = 8 << 20

func (c *PasswordLoginClient) request(ctx context.Context, stage, method, path string, body []byte, headers http.Header) ([]byte, *http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to prepare request")
		return nil, nil, &PasswordLoginError{Kind: PasswordLoginUnavailable, Stage: stage}
	}
	req.Header = c.headers.Clone()
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	maps.Copy(req.Header, headers)
	started := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to send login request")
		return nil, nil, &PasswordLoginError{Kind: PasswordLoginUnavailable, Stage: stage}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxLoginResponseBytes+1))
	zerolog.Ctx(ctx).Debug().
		Str("stage", stage).
		Str("method", method).
		Int("status", resp.StatusCode).
		Int("response_bytes", len(data)).
		Dur("duration", time.Since(started)).
		Msg("LinkedIn native login request")
	c.logRedactedLoginResponse(ctx, stage, method, path, resp, data, err != nil)
	if ctx.Err() != nil {
		return nil, resp, ctx.Err()
	} else if err != nil || len(data) > maxLoginResponseBytes {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to read response")
		return nil, resp, &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: stage, Status: resp.StatusCode}
	}
	var kind PasswordLoginErrorKind
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		kind = PasswordLoginRateLimited
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == 999:
		kind = PasswordLoginBlocked
	case resp.StatusCode >= 500:
		kind = PasswordLoginUnavailable
	case resp.StatusCode >= 400:
		kind = PasswordLoginRejected
	}
	if kind != "" {
		return data, resp, &PasswordLoginError{Kind: kind, Stage: stage, Status: resp.StatusCode}
	}
	return data, resp, nil
}

func (c *PasswordLoginClient) bootstrap(ctx context.Context) (*passwordLoginPage, http.Header, error) {
	path := "/login"
	for range 5 {
		data, resp, err := c.request(ctx, "bootstrap", http.MethodGet, path, nil, http.Header{
			"Accept": {"text/html,application/xhtml+xml"},
		})
		if err != nil {
			return nil, nil, err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			location, err := resp.Location()
			if err != nil || !c.sameOrigin(location) {
				return nil, nil, &PasswordLoginError{Kind: PasswordLoginBlocked, Stage: "bootstrap", Status: resp.StatusCode}
			}
			if strings.HasPrefix(location.Path, "/checkpoint/") || location.Path == "/authwall" {
				return nil, nil, c.checkpointError(ctx, location, "bootstrap", resp.StatusCode)
			}
			if strings.HasPrefix(location.Path, "/zh-cn/customer/") {
				return nil, nil, &PasswordLoginError{Kind: PasswordLoginRegionLocked, Stage: "bootstrap", Status: resp.StatusCode}
			}
			path = location.RequestURI()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return nil, nil, &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: "bootstrap", Status: resp.StatusCode}
		}
		page, err := parsePasswordLoginPage(data)
		if err != nil {
			// LinkedIn 改版会让这里的解析直接失效（2026-12-08 实测：
			// bootstrap 与 completion 两级同时解析失败，说明是页面结构变了，
			// 不是 IP/风控）。把原始响应落盘，才能离线比对到底改了什么。
			p := dumpForDiagnosis("bootstrap", data)
			zerolog.Ctx(ctx).Warn().
				Str("dump", p).Int("bytes", len(data)).
				Msg("bootstrap 页面解析失败，原始响应已落盘")
			return nil, nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "bootstrap", Status: resp.StatusCode, Dump: p}
		}
		return page, resp.Header, nil
	}
	return nil, nil, &PasswordLoginError{Kind: PasswordLoginBlocked, Stage: "bootstrap"}
}

func (c *PasswordLoginClient) sameOrigin(location *url.URL) bool {
	base, _ := url.Parse(c.baseURL)
	return location.Scheme == base.Scheme && location.Host == base.Host && location.User == nil
}

func (c *PasswordLoginClient) Login(ctx context.Context, identifier, password string) (*PasswordLoginSession, error) {
	if strings.TrimSpace(identifier) == "" || password == "" {
		return nil, &PasswordLoginError{Kind: PasswordLoginRejected, Stage: "input"}
	}
	page, bootstrapHeaders, err := c.bootstrap(ctx)
	if err != nil {
		return nil, err
	}
	if c.jar.GetCookie(LinkedInCookieJSESSIONID) == "" {
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "bootstrap_cookies"}
	}
	if screen := bootstrapHeaders.Get("X-Li-Leaf-Screen-Id"); strings.HasPrefix(screen, "com.linkedin.sdui.") {
		page.ScreenID = screen
	}
	body, err := page.request(identifier, password)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to prepare password submit request")
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "request"}
	}
	// 必须存**副本**：postAuthentication 里 defer clear(body) 会把原数组擦掉，
	// 存引用的话兜底路径拿到的是一串 \x00（实测表现为 unsupported_bootstrap）。
	c.authBody = append([]byte(nil), body...)
	c.bootstrapHeaders = bootstrapHeaders.Clone()
	return c.postAuthentication(ctx, passwordAuthenticationRequest, body, bootstrapHeaders, "authenticate", "/login")
}

func (c *PasswordLoginClient) rscHeaders(bootstrapHeaders http.Header, refererPath, pageKey string) http.Header {
	version := bootstrapHeaders.Get("X-Li-Application-Version")
	if version == "" {
		return nil
	}
	trackingID := bootstrapHeaders.Get("X-Li-Page-Instance-Tracking-Id")
	if trackingID == "" {
		id := uuid.New()
		trackingID = base64.StdEncoding.EncodeToString(id[:])
	}
	tracking := exerrors.Must(json.Marshal(map[string]any{
		"clientVersion":    version,
		"mpVersion":        version,
		"mpName":           "web",
		"osName":           "web",
		"deviceFormFactor": "DESKTOP",
		"displayDensity":   1,
		"displayWidth":     1920,
		"displayHeight":    1080,
	}))
	return http.Header{
		"Accept":                         {"*/*"},
		"Content-Type":                   {"application/json"},
		"Origin":                         {c.baseURL},
		"Referer":                        {c.baseURL + refererPath},
		"Csrf-Token":                     {strings.Trim(c.jar.GetCookie(LinkedInCookieJSESSIONID), `"`)},
		"X-Li-Rsc-Stream":                {"true"},
		"X-Li-Application-Version":       {version},
		"X-Li-Application-Instance":      {bootstrapHeaders.Get("X-Li-Application-Instance")},
		"X-Li-Page-Instance-Tracking-Id": {trackingID},
		"X-Li-Anchor-Page-Key":           {pageKey},
		"X-Li-Page-Instance":             {"urn:li:page:" + pageKey + ";" + trackingID},
		"X-Li-Track":                     {string(tracking)},
		"Sec-Fetch-Dest":                 {"empty"},
		"Sec-Fetch-Mode":                 {"cors"},
		"Sec-Fetch-Site":                 {"same-origin"},
	}
}

func (c *PasswordLoginClient) postAuthentication(ctx context.Context, requestID string, body []byte, bootstrapHeaders http.Header, stage, refererPath string) (*PasswordLoginSession, error) {
	defer clear(body)
	headers := c.rscHeaders(bootstrapHeaders, refererPath, "d_flagship3_login")
	if headers == nil {
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "bootstrap_headers"}
	}
	data, resp, err := c.request(ctx, stage, http.MethodPost, serverRequestPath(requestID), body, headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if location, err := resp.Location(); err == nil && c.sameOrigin(location) && strings.HasPrefix(location.Path, "/checkpoint/") {
			return nil, c.checkpointError(ctx, location, stage, resp.StatusCode)
		}
		return nil, &PasswordLoginError{Kind: PasswordLoginChallenge, Stage: stage, Status: resp.StatusCode}
	}
	result, err := parsePasswordLoginResponse(data)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to parse password login response")
		return nil, &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: stage, Status: resp.StatusCode}
	}
	if len(result.Response.Errors) > 0 || result.InlineCredentialError {
		return nil, &PasswordLoginError{Kind: PasswordLoginRejected, Stage: stage, Status: resp.StatusCode}
	}
	if result.AppChallengeCompletion != nil {
		c.appChallengeCompletion = result.AppChallengeCompletion
	}
	for _, action := range result.Response.CompletionAction.Actions {
		location := action.Value.Content.URL.URLValue.URL
		parsed, err := url.Parse(location)
		if err != nil || parsed.User != nil || (parsed.IsAbs() && !c.sameOrigin(parsed)) || parsed.Host != "" && !parsed.IsAbs() {
			continue
		}
		if strings.HasPrefix(parsed.Path, "/checkpoint/") || parsed.Path == "/authwall" {
			return nil, c.checkpointError(ctx, parsed, stage, resp.StatusCode)
		}
		if (parsed.Path == "/feed/" || parsed.Path == "/feed") && c.jar.GetCookie("li_at") != "" && c.jar.GetCookie(LinkedInCookieJSESSIONID) != "" {
			if err = ctx.Err(); err != nil {
				return nil, err
			}
			return &PasswordLoginSession{Cookies: c.jar, BrowserHeaders: c.headers.Clone()}, nil
		}
	}
	if result.AppChallenge != nil && c.appChallengeCompletion != nil {
		if app := newAppChallenge(result.AppChallenge, c.appChallengeCompletion); app != nil {
			checkpoint := &PasswordCheckpoint{client: c, path: refererPath, headers: bootstrapHeaders, app: app}
			return nil, &PasswordLoginError{Kind: PasswordLoginChallenge, Stage: stage, Status: resp.StatusCode, checkpoint: checkpoint}
		}
	}
	if result.ChallengeRoute != nil && requestID != passwordChallengeRouteRequest {
		screenID := "com.linkedin.sdui.flagshipnav.login.Login"
		if screen := bootstrapHeaders.Get("X-Li-Leaf-Screen-Id"); strings.HasPrefix(screen, "com.linkedin.sdui.") {
			screenID = screen
		}
		body, err := marshalLoginAction(result.ChallengeRoute, []any{}, screenID)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to marshal challenge route action")
			return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "challenge_route"}
		}
		return c.postAuthentication(ctx, passwordChallengeRouteRequest, body, bootstrapHeaders, "challenge_route", refererPath)
	}
	// 走到这里说明：200、无 errors、但 completionAction 里既没有 checkpoint 路径，
	// 也没有「/feed/ + li_at + JSESSIONID」的完整组合。
	// 以前这里直接返回 bad_response，日志里看不出到底是「跳转路径不认识」还是
	// 「路径对但 cookie 没拿到」—— 这两种的处理办法完全不同（前者要改解析，后者是风控）。
	// SDUI 形式的 reCAPTCHA：不是 URL 跳转，而是「Navigate 到验证码屏幕」。
	// 这里必须单独识别 —— 否则会落到下面的 bad_response，客户端只看到一句
	// 「HTTP 200」而完全不知道其实是被要求过人机验证（2026-12-08 实测）。
	var captchaScreen map[string]any
	visitFlightRows(data, func(_ string, value any) {
		if captchaScreen == nil {
			captchaScreen = findCaptchaChallengeScreen(value, 0)
		}
	})
	if captchaScreen != nil {
		cp := &PasswordCheckpoint{
			client:  c,
			path:    "/login", // 2captcha 需要 pageURL；SDUI 屏幕没有独立 URL，用登录页
			headers: c.headers.Clone(),
			captcha: newCaptchaChallenge(captchaScreen),
		}
		fmt.Fprintf(os.Stderr, "LI_CAPTCHA detected stage=%s sitekey=%s\n", stage, cp.RecaptchaSitekey())
		return nil, &PasswordLoginError{Kind: PasswordLoginChallenge, Stage: stage, Status: resp.StatusCode, checkpoint: cp}
	}

	var dumpPath string
	{
		paths := make([]string, 0, len(result.Response.CompletionAction.Actions))
		for _, a := range result.Response.CompletionAction.Actions {
			paths = append(paths, a.Value.Content.URL.URLValue.URL)
		}
		dumpPath = dumpForDiagnosis("completion", data)
		fmt.Fprintf(os.Stderr, "LI_DIAG completion_actions=%v has_li_at=%v has_jsessionid=%v\n",
			paths, c.jar.GetCookie("li_at") != "", c.jar.GetCookie(LinkedInCookieJSESSIONID) != "")
		zerolog.Ctx(ctx).Warn().
			Strs("completion_actions", paths).
			Bool("has_li_at", c.jar.GetCookie("li_at") != "").
			Bool("has_jsessionid", c.jar.GetCookie(LinkedInCookieJSESSIONID) != "").
			Int("actions", len(paths)).
			Msg("Password login: 未识别的完成态（既非 checkpoint 也非 /feed/）")
	}
	return nil, &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: "completion", Status: resp.StatusCode, Dump: dumpPath}
}

func IsPasswordLoginError(err error, kind PasswordLoginErrorKind) bool {
	var loginErr *PasswordLoginError
	return errors.As(err, &loginErr) && loginErr.Kind == kind
}

// dumpForDiagnosis 把登录响应的原始内容落盘（仅排障用）。
//
// 为什么落文件而不是打日志：登录页/响应里含 csrfToken、chpToken 等一次性凭证，
// 打日志会把它们写进长期日志系统；落 /tmp 只在排障期间存在，事后删除即可。
// 返回文件路径，日志里只记路径与字节数。
func dumpForDiagnosis(prefix string, data []byte) string {
	name := fmt.Sprintf("li-%s-%d.bin", prefix, time.Now().Unix())
	path := filepath.Join(os.TempDir(), name)
	err := os.WriteFile(path, data, 0o600)
	if err != nil {
		path = ""
	}
	// 用 stderr 打一条纯文本标记：linkedingo 的 zerolog 在 omni 里没有初始化，
	// zerolog 输出会被丢弃（2026-12-08 排查时踩到，等于没日志）。
	fmt.Fprintf(os.Stderr, "LI_DIAG prefix=%s bytes=%d path=%s err=%v\n", prefix, len(data), path, err)
	return path
}
