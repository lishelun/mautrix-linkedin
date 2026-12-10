// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
//
// reCAPTCHA 挑战以 **SDUI 屏幕**形式下发（不是 /checkpoint/ 页面）时的处理。
//
// 背景（2026-12-08 实测）：LinkedIn 灰度后，账密登录通过后返回的不再是
// URL 重定向，而是：
//
//	completionAction.actions[0] = Navigate → screen
//	  screenId: com.linkedin.sdui.flagshipnav.trustinterventions.ReCaptchaChallengeScreenData
//	  pageKey : recaptcha_challenge
//	  payload.flowData: { challengeId, challengeType, trackingId, workflowId }
//
// 初始响应里**没有**提交动作（requestId 出现 0 次），只有 siteKey。
// 提交动作要像上游 #160 处理「App 内确认」那样，先 POST 一次 navigation
// 把 screen 数据拉回来，才能从中找到 ServerRequest。
//
// 本文件即照 #160（login_app_challenge.go）的同构实现：拉 screen → 找提交动作 →
// 把 2captcha 解出的 token 塞进 payload 提交。
package linkedingo

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"strings"

	"github.com/rs/zerolog"
)

const (
	// captchaChallengeScreen LinkedIn 把 reCAPTCHA 挑战放在这个 SDUI 屏幕里。
	captchaChallengeScreen = "com.linkedin.sdui.flagshipnav.trustinterventions.ReCaptchaChallengeScreenData"
	// captchaChallengePageKey 对应屏幕的 pageKey，rscHeaders 需要它。
	captchaChallengePageKey = "recaptcha_challenge"
)

// captchaChallenge 一次进行中的 SDUI reCAPTCHA 挑战。
type captchaChallenge struct {
	screen  map[string]any
	siteKey string
	// submit 拉 screen 数据后找到的「提交验证结果」动作；nil 表示还没拉到。
	submit map[string]any
}

// newCaptchaChallenge 从 completionAction 的 Navigate 动作构造（不是这个屏幕返回 nil）。
func newCaptchaChallenge(screen map[string]any) *captchaChallenge {
	if screen == nil {
		return nil
	}
	if id, _ := screen["screenId"].(string); id != captchaChallengeScreen {
		return nil
	}
	cc := &captchaChallenge{screen: screen}
	cc.siteKey = findKeyString(screen, "siteKey", 0)
	return cc
}

// findKeyString 深度优先找第一个名为 key 的字符串值。
//
// 为什么不固定路径：LinkedIn 的 screen payload 层级随版本变，
// siteKey 有时在 requestedArguments.payload.flowData 下，有时在 newHierarchy 里。
func findKeyString(value any, key string, depth int) string {
	if depth > 100 {
		return ""
	}
	switch v := value.(type) {
	case map[string]any:
		if s, ok := v[key].(string); ok && s != "" {
			return s
		}
		for _, child := range v {
			if s := findKeyString(child, key, depth+1); s != "" {
				return s
			}
		}
	case []any:
		for _, child := range v {
			if s := findKeyString(child, key, depth+1); s != "" {
				return s
			}
		}
	}
	return ""
}

// collectServerRequests 收集整棵数据里所有 ServerRequest 动作。
func collectServerRequests(value any, depth int, out *[]map[string]any) {
	if depth > 100 {
		return
	}
	switch v := value.(type) {
	case map[string]any:
		if id, ok := v["requestId"].(string); ok && id != "" && object(v["requestedArguments"]) != nil {
			*out = append(*out, v)
			return
		}
		for _, child := range v {
			collectServerRequests(child, depth+1, out)
		}
	case []any:
		for _, child := range v {
			collectServerRequests(child, depth+1, out)
		}
	}
}

// openCaptchaChallenge 拉取 screen 数据，并从中定位提交动作。
func (c *PasswordCheckpoint) openCaptchaChallenge(ctx context.Context) error {
	if c.captcha == nil {
		return &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "captcha_challenge"}
	}
	headers := c.client.rscHeaders(c.headers, "/login", captchaChallengePageKey)
	if headers == nil {
		headers = c.headers
	}
	// 与 openAppChallenge 同构：把屏幕的 requestedArguments 原样带上，
	// 只补 states / screenId / knownTemplateIds 三个字段。
	args := maps.Clone(object(c.captcha.screen["requestedArguments"]))
	args["states"] = []any{}
	args["screenId"] = captchaChallengeScreen
	args["knownTemplateIds"] = []string{}
	body, err := json.Marshal(map[string]any{"clientArguments": args, "isModal": true})
	if err != nil {
		return &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "captcha_challenge"}
	}
	path := "/flagship-web/rsc-action/actions/navigation?screenId=" + captchaChallengeScreen + "&sduiid=" + captchaChallengeScreen
	data, resp, err := c.client.request(ctx, "captcha_challenge", http.MethodPost, path, body, headers)
	if err != nil {
		// request() 对 5xx 会直接返回 error（kind=unavailable），响应体仍在 data 里。
		// 不打印就只能看到"500"，无从判断是 pageKey、sduiid 还是 body 结构问题。
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		head := data
		if len(head) > 400 {
			head = head[:400]
		}
		fmt.Fprintf(os.Stderr, "LI_CAPTCHA nav_err status=%d err=%v body=%.400s\n", status, err, string(head))
		return err
	}
	if resp.StatusCode != http.StatusOK {
		// 500 说明请求形态不对（不是 token 问题）。把响应体与关键头打出来，
		// 否则只知道"500"，无从判断是 pageKey、sduiid 还是 body 结构的问题。
		head := data
		if len(head) > 400 {
			head = head[:400]
		}
		fmt.Fprintf(os.Stderr, "LI_CAPTCHA nav_failed status=%d pagekey=%s body=%.400s\n",
			resp.StatusCode, captchaChallengePageKey, string(head))
		return &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: "captcha_challenge", Status: resp.StatusCode}
	}

	var actions []map[string]any
	visitFlightRows(data, func(_ string, value any) {
		collectServerRequests(value, 0, &actions)
	})

	ids := make([]string, 0, len(actions))
	for _, a := range actions {
		if id, ok := a["requestId"].(string); ok {
			ids = append(ids, id)
		}
	}
	if sk := findKeyString(data, "siteKey", 0); sk != "" {
		c.captcha.siteKey = sk
	}
	// 纯文本诊断：linkedingo 的 zerolog 在 omni 里没初始化，日志会被丢弃。
	fmt.Fprintf(os.Stderr, "LI_CAPTCHA screen_requests=%v sitekey=%s\n", ids, c.captcha.siteKey)

	// 选一个像「提交挑战结果」的请求：
	// 名字里带 challenge/captcha 的优先；否则退化为第一个 ServerRequest。
	for _, a := range actions {
		id, _ := a["requestId"].(string)
		low := strings.ToLower(id)
		if strings.Contains(low, "challenge") || strings.Contains(low, "captcha") || strings.Contains(low, "verify") {
			c.captcha.submit = a
			break
		}
	}
	if c.captcha.submit == nil && len(actions) > 0 {
		c.captcha.submit = actions[0]
	}
	if c.captcha.submit == nil {
		return &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "captcha_challenge"}
	}
	return nil
}

// SolveCaptcha 提交 2captcha 解出的 token，成功后返回会话。
//
// 字段名是最大不确定性：LinkedIn 不同版本用过 captchaUserResponseToken /
// recaptchaResponseToken / challengeResponse。这里三个都塞 —— 服务端会忽略多余字段，
// 但**不能漏**正确的那个（漏了就是 401/e400，且看不出原因）。
func (c *PasswordCheckpoint) SolveCaptcha(ctx context.Context, token string) (*PasswordLoginSession, error) {
	if c.captcha == nil {
		return nil, &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: "captcha"}
	}
	if token == "" {
		return nil, &PasswordLoginError{Kind: PasswordLoginRejected, Stage: "captcha_token_missing"}
	}
	if c.captcha.submit == nil {
		if err := c.openCaptchaChallenge(ctx); err != nil {
			// 打开屏幕被拒（LinkedIn 对这个 rsc 端点返回空 HTML + 500）时，
			// 退回**浏览器里的真实做法**：把上一次 login.authenticate 原样再发一次，
			// payload 里多带一个 captchaUserResponseToken。
			// 这条路径不依赖任何"提交动作"，只要 token 有效就应当放行。
			fmt.Fprintf(os.Stderr, "LI_CAPTCHA nav_rejected -> retry authenticate with token\n")
			return c.retryAuthenticateWithCaptcha(ctx, token)
		}
	}
	action := maps.Clone(c.captcha.submit)
	args := maps.Clone(object(action["requestedArguments"]))
	payload := maps.Clone(object(args["payload"]))
	if payload == nil {
		payload = map[string]any{}
	}
	payload["captchaUserResponseToken"] = token
	payload["recaptchaResponseToken"] = token
	payload["challengeResponse"] = token
	args["payload"] = payload
	action["requestedArguments"] = args

	body, err := marshalLoginAction(action, []any{}, captchaChallengeScreen)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to marshal captcha challenge request")
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "captcha_submit"}
	}
	requestID, _ := action["requestId"].(string)
	data, resp, err := c.client.request(ctx, "captcha_submit", http.MethodPost, serverRequestPath(requestID), body, c.headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: "captcha_submit", Status: resp.StatusCode}
	}

	// 成功判据：拿到了 li_at。拿不到就说明 token 被拒（或还要下一步），
	// 把响应前 300 字节打出来，便于对照 LinkedIn 的真实返回。
	if c.client.jar.GetCookie("li_at") != "" && c.client.jar.GetCookie(LinkedInCookieJSESSIONID) != "" {
		return &PasswordLoginSession{Cookies: c.client.jar, BrowserHeaders: c.headers.Clone()}, nil
	}
	head := data
	if len(head) > 300 {
		head = head[:300]
	}
	fmt.Fprintf(os.Stderr, "LI_CAPTCHA submit_no_liat request=%s resp=%.300s\n", requestID, string(head))
	return nil, &PasswordLoginError{Kind: PasswordLoginChallenge, Stage: "captcha_submit", Status: resp.StatusCode}
}

// findCaptchaChallengeScreen 在任意响应结构里找「Navigate 到 reCAPTCHA 屏幕」。
//
// 为什么扫原始字节而不是用 typed struct：linkedingo 的 completion action 结构体
// 只声明了 newComponent / url 两种 content，screen 字段不在类型里。
func findCaptchaChallengeScreen(value any, depth int) map[string]any {
	if depth > 100 {
		return nil
	}
	switch v := value.(type) {
	case map[string]any:
		if v["$type"] == "proto.sdui.actions.core.Navigate" {
			screen := object(object(object(v["value"])["content"])["screen"])
			if screen["screenId"] == captchaChallengeScreen {
				return screen
			}
		}
		for _, child := range v {
			if s := findCaptchaChallengeScreen(child, depth+1); s != nil {
				return s
			}
		}
	case []any:
		for _, child := range v {
			if s := findCaptchaChallengeScreen(child, depth+1); s != nil {
				return s
			}
		}
	}
	return nil
}

// retryAuthenticateWithCaptcha 用「重发 authenticate + token」的方式提交验证码。
//
// 依据：浏览器里过完 captcha 后，页面并不会调用什么新接口，
// 而是把同一个 login.authenticate 再提交一次（payload 多一个 captchaUserResponseToken）。
func (c *PasswordCheckpoint) retryAuthenticateWithCaptcha(ctx context.Context, token string) (*PasswordLoginSession, error) {
	raw := c.client.authBody
	if len(raw) == 0 {
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "captcha_retry"}
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "captcha_retry"}
	}
	payload := findPayloadMap(body, 0)
	if payload == nil {
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "captcha_retry"}
	}
	payload["captchaUserResponseToken"] = token
	out, err := json.Marshal(body)
	if err != nil {
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "captcha_retry"}
	}
	// 用 postAuthentication 而不是裸 request：
	// 它会带上 Csrf-Token / Origin / Referer 等一整套认证头（App 确认那条路也是它），
	// 裸 request 少了这些会直接拿不到响应（实测 HTTP 0）。
	// 必须用登录时的 bootstrap 头（含 X-Li-Application-Version），
	// 用默认浏览器头会让 rscHeaders 返回 nil → unsupported_bootstrap at bootstrap_headers。
	baseHeaders := c.client.bootstrapHeaders
	if baseHeaders == nil {
		baseHeaders = c.headers
	}
	session, perr := c.client.postAuthentication(ctx, passwordAuthenticationRequest, out, baseHeaders, "captcha_retry", "/login")
	if perr != nil {
		fmt.Fprintf(os.Stderr, "LI_CAPTCHA retry_err err=%v\n", perr)
		return nil, perr
	}
	fmt.Fprintf(os.Stderr, "LI_CAPTCHA retry_ok has_li_at=%v\n", session.Cookies.GetCookie("li_at") != "")
	return session, nil
}

// findPayloadMap 找到请求体里最深一层的 payload 对象（token 要放这里）。
func findPayloadMap(value any, depth int) map[string]any {
	if depth > 20 {
		return nil
	}
	m, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	if p, ok := m["payload"].(map[string]any); ok {
		if deeper := findPayloadMap(p, depth+1); deeper != nil {
			return deeper
		}
		return p
	}
	for _, child := range m {
		if found := findPayloadMap(child, depth+1); found != nil {
			return found
		}
	}
	return nil
}
