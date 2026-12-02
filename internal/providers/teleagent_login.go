package providers

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Account-password auto login for 电信星辰智能体. The master-auth SPA flow was
// reverse-engineered from the production bundles (Verify / MasterAuth / user
// chunks) and verified end-to-end against the live service 2026-12-02:
//
//  1. POST /teleai-api/upms/public/captcha/get (AJ-Captcha blockPuzzle) →
//     repData{secretKey, originalImageBase64, jigsawImageBase64, token}
//  2. Locate the puzzle gap in the background PNG (whiteness shape diff);
//     pointJson = AES-128-ECB(secretKey, {"x":<gapX>,"y":5}) — the SPA
//     hardcodes y=5 for blockPuzzle.
//  3. POST /teleai-api/upms/public/captcha/check → repCode "0000";
//     captchaVerification = AES-128-ECB(secretKey, token+"---"+<pointJson plain>)
//  4. GET /teleai-api/upms/public/auth/getRsaPublicKey → data{publicKey (raw
//     base64 SPKI), keyId}
//  5. Client AES-GCM-128 key + 12B iv; the password is sealed with AAD
//     "loginName=..&keyId=..&timestamp=<ms>&requestId=<uuid>&clientId=..";
//     ciphertext/tag = the seal split before the trailing 16-byte tag;
//     encryptedKeyIv = RSA-OAEP-SHA256(serverPub, key|iv 28 bytes). The body
//     also carries a freshly generated client RSA-2048 SPKI (publicKey field).
//  6. POST /teleai-api/upms/public/auth/accountNameLogin → code "10980001" +
//     data.redirectUri. NOTE: captchaCheckResult is an OBJECT
//     {"captchaVerification": <encrypted>} — sending the encrypted string
//     directly makes the backend fail the JSON bind and return the generic
//     10980005 "系统繁忙" (HTTP 500).
//  7. GET data.redirectUri with the cookie jar (step 6 set the operToken
//     cookie on teleai.com.cn) — the redirect chain lands on
//     agent.teleai.com.cn and sets the operationToken cookie
//     ("Em9xR4:eyJ…" tenant-prefixed JWT) whose value is the portal x-token.
//
// UPMS business codes observed: 10980001 ok, 10980004 missing/invalid captcha
// (图形验证错误), 10980005 generic failure (500), 10980039 wrong account or
// password, 10980049 first-login password reset required.
const (
	teleagentAuthBase     = "https://www.teleai.com.cn"
	teleagentCaptchaGet   = "/teleai-api/upms/public/captcha/get"
	teleagentCaptchaCheck = "/teleai-api/upms/public/captcha/check"
	teleagentRsaKeyPath   = "/teleai-api/upms/public/auth/getRsaPublicKey"
	teleagentLoginPath    = "/teleai-api/upms/public/auth/accountNameLogin"
	teleagentClientID     = "Z2veLLEHhZfq3hb5hWIwqJuPajIuasYi"
)

// teleagentRedirectURI is the OAuth redirect the login response hands back
// (the agent-portal cookie-planting endpoint, state = the points page).
func teleagentRedirectURI() string {
	return "https://agent.teleai.com.cn/superCowork/sapi/cowork/auth?source=4&state=" +
		url.QueryEscape("https://agent.teleai.com.cn/meter/teleagent/user/portal/star-bill")
}

// teleagentSession is a cached auto-login token. The operationToken JWT lives
// ~30 days; the in-memory cache only needs to survive between refresh rounds
// — a 401 forces a fresh mint (ctyun precedent). Tokens are not persisted:
// after an app restart the first query logs in again automatically.
type teleagentSession struct {
	token    string
	mintedAt time.Time
}

var (
	teleagentMu    sync.Mutex
	teleagentCache = map[string]*teleagentSession{} // key = provider ID
)

// ---- crypto helpers ----

// ecbEncrypter implements cipher.BlockMode for AES-ECB (the AJ-Captcha wire
// format; Go's stdlib deliberately omits ECB).
type ecbEncrypter struct{ b cipher.Block }

func (e ecbEncrypter) BlockSize() int { return e.b.BlockSize() }

func (e ecbEncrypter) CryptBlocks(dst, src []byte) {
	bs := e.b.BlockSize()
	for len(src) >= bs {
		e.b.Encrypt(dst[:bs], src[:bs])
		src = src[bs:]
		dst = dst[bs:]
	}
}

// teleagentAESECBEncrypt AES-encrypts with PKCS#7 padding in ECB mode and
// returns the base64 ciphertext (CryptoJS AES.encrypt(...).toString() shape
// with a Utf8-parsed 16-byte key, i.e. AES-128).
func teleagentAESECBEncrypt(key, plain []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	pad := block.BlockSize() - len(plain)%block.BlockSize()
	buf := make([]byte, len(plain)+pad)
	copy(buf, plain)
	for i := len(plain); i < len(buf); i++ {
		buf[i] = byte(pad)
	}
	out := make([]byte, len(buf))
	ecbEncrypter{block}.CryptBlocks(out, buf)
	return base64.StdEncoding.EncodeToString(out), nil
}

// teleagentUUID formats a random RFC 4122 v4 UUID.
func teleagentUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---- captcha solving ----

func teleagentDecodePNG(b64 string) (*image.NRGBA, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if n, ok := img.(*image.NRGBA); ok {
		return n, nil
	}
	dst := image.NewNRGBA(img.Bounds())
	draw.Draw(dst, img.Bounds(), img, img.Bounds().Min, draw.Src)
	return dst, nil
}

// teleagentLocateGap finds the puzzle gap's left edge in background
// coordinates (the value the SPA feeds as pointJson x). The jigsaw piece is
// punched out of the photo and re-composited brighter, so the mask region is
// near-white while its 3px halo is not: score every candidate offset by the
// whiteness ratio inside the mask minus the ratio in the surrounding band.
func teleagentLocateGap(bg, jig *image.NRGBA) int {
	bgW := bg.Bounds().Dx()
	bgH := bg.Bounds().Dy()
	jigW := jig.Bounds().Dx()
	jigH := jig.Bounds().Dy()
	minX, maxX, minY, maxY := -1, -1, -1, -1
	for y := 0; y < jigH; y++ {
		for x := 0; x < jigW; x++ {
			if jig.NRGBAAt(x, y).A > 160 {
				if minX < 0 || x < minX {
					minX = x
				}
				if x > maxX {
					maxX = x
				}
				if minY < 0 || y < minY {
					minY = y
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if minX < 0 {
		return -1
	}
	mw := maxX - minX + 1
	white := func(c struct{ R, G, B uint8 }) bool {
		mx := int(c.R)
		if c.G > c.R {
			mx = int(c.G)
		}
		if int(c.B) > mx {
			mx = int(c.B)
		}
		mn := int(c.R)
		if int(c.G) < mn {
			mn = int(c.G)
		}
		if int(c.B) < mn {
			mn = int(c.B)
		}
		return mx >= 210 && mx-mn <= 40
	}
	type rgb struct{ R, G, B uint8 }
	at := func(img *image.NRGBA, x, y int) rgb {
		c := img.NRGBAAt(x, y)
		return rgb{c.R, c.G, c.B}
	}
	best, bestD := -1, math.Inf(-1)
	for x := 0; x+mw <= bgW; x++ {
		var inW, inN, outW, outN float64
		for y := minY - 3; y <= maxY+3; y++ {
			for dx := -3; dx < mw+3; dx++ {
				ox := x + dx
				if ox < 0 || ox >= bgW || y < 0 || y >= bgH {
					continue
				}
				inside := y >= minY && y <= maxY && dx >= 0 && dx < mw &&
					jig.NRGBAAt(minX+dx, y).A > 160
				w := white(at(bg, ox, y))
				if inside {
					inN++
					if w {
						inW++
					}
				} else {
					outN++
					if w {
						outW++
					}
				}
			}
		}
		d := inW/math.Max(1, inN) - outW/math.Max(1, outN)
		if d > bestD {
			bestD, best = d, x
		}
	}
	return best
}

type teleagentCaptchaRep struct {
	RepCode string `json:"repCode"`
	RepMsg  string `json:"repMsg"`
	RepData struct {
		Token               string `json:"token"`
		SecretKey           string `json:"secretKey"`
		OriginalImageBase64 string `json:"originalImageBase64"`
		JigsawImageBase64   string `json:"jigsawImageBase64"`
	} `json:"repData"`
}

type teleagentCheckBody struct {
	CaptchaType string `json:"captchaType"`
	PointJSON   string `json:"pointJson"`
	Token       string `json:"token"`
}

// teleagentSolveCaptcha runs get → locate → check, retrying with a fresh
// captcha when the located offset misses, and returns the encrypted
// captchaVerification for the login body.
func teleagentSolveCaptcha(ctx context.Context, client *http.Client) (string, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(800 * time.Millisecond):
			}
		}
		code, body, err := teleagentAuthDo(ctx, client, http.MethodPost,
			teleagentAuthBase+teleagentCaptchaGet,
			strings.NewReader(`{"captchaType":"blockPuzzle"}`),
			map[string]string{"Content-Type": "application/json"})
		if err != nil {
			lastErr = err
			continue
		}
		if code != http.StatusOK {
			lastErr = fmt.Errorf("captcha get: HTTP %d", code)
			continue
		}
		var cap teleagentCaptchaRep
		if err := json.Unmarshal(body, &cap); err != nil {
			lastErr = err
			continue
		}
		if cap.RepCode != "0000" {
			lastErr = fmt.Errorf("captcha get: %s", cap.RepMsg)
			continue
		}
		bg, err := teleagentDecodePNG(cap.RepData.OriginalImageBase64)
		if err != nil {
			lastErr = err
			continue
		}
		jig, err := teleagentDecodePNG(cap.RepData.JigsawImageBase64)
		if err != nil {
			lastErr = err
			continue
		}
		gapX := teleagentLocateGap(bg, jig)
		if gapX < 0 {
			lastErr = errors.New("缺口定位失败")
			continue
		}
		plain := fmt.Sprintf(`{"x":%d,"y":5}`, gapX)
		pointJSON, err := teleagentAESECBEncrypt([]byte(cap.RepData.SecretKey), []byte(plain))
		if err != nil {
			lastErr = err
			continue
		}
		chk, _ := json.Marshal(teleagentCheckBody{
			CaptchaType: "blockPuzzle",
			PointJSON:   pointJSON,
			Token:       cap.RepData.Token,
		})
		code, body, err = teleagentAuthDo(ctx, client, http.MethodPost,
			teleagentAuthBase+teleagentCaptchaCheck,
			bytes.NewReader(chk),
			map[string]string{"Content-Type": "application/json"})
		if err != nil {
			lastErr = err
			continue
		}
		var rep struct {
			RepCode string `json:"repCode"`
			RepMsg  string `json:"repMsg"`
		}
		if err := json.Unmarshal(body, &rep); err != nil {
			lastErr = err
			continue
		}
		if rep.RepCode != "0000" {
			lastErr = fmt.Errorf("captcha check: %s (%s)", rep.RepMsg, rep.RepCode)
			continue
		}
		return teleagentAESECBEncrypt([]byte(cap.RepData.SecretKey),
			[]byte(cap.RepData.Token+"---"+plain))
	}
	if lastErr == nil {
		lastErr = errors.New("滑块验证失败")
	}
	return "", lastErr
}

// ---- login ----

type teleagentCaptchaCheckResult struct {
	CaptchaVerification string `json:"captchaVerification"`
}

type teleagentLoginBody struct {
	LoginName          string                       `json:"loginName"`
	KeyID              string                       `json:"keyId"`
	Timestamp          int64                        `json:"timestamp"`
	RequestID          string                       `json:"requestId"`
	RedirectURI        string                       `json:"redirectUri"`
	ClientID           string                       `json:"clientId"`
	EncryptedKeyIv     string                       `json:"encryptedKeyIv"`
	Ciphertext         string                       `json:"ciphertext"`
	Tag                string                       `json:"tag"`
	InvitationCode     string                       `json:"invitationCode"`
	CaptchaCheckResult *teleagentCaptchaCheckResult `json:"captchaCheckResult"`
	PublicKey          string                       `json:"publicKey"`
}

type teleagentLoginResp struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	Data    struct {
		RedirectURI string `json:"redirectUri"`
	} `json:"data"`
}

func teleagentAuthDo(ctx context.Context, client *http.Client, method, u string, body io.Reader, hdr map[string]string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", teleagentUA)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, b, err
}

// teleagentUPMSCode extracts the textual business code of a UPMS envelope
// (its code is a JSON string such as "10980001").
func teleagentUPMSCode(body []byte) (string, string, error) {
	var env struct {
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return "", "", fmt.Errorf("invalid envelope: %w", err)
	}
	return strings.Trim(strings.TrimSpace(string(env.Code)), `"`), env.Message, nil
}

// teleagentAccountLogin runs the full account-password login dance and
// returns the minted portal token (the operationToken cookie value, sent by
// the portal as the x-token header).
func teleagentAccountLogin(ctx context.Context, username, password string) (string, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 30 * time.Second, Jar: jar}

	// Seed cookies the way the master-auth page load does (best effort; the
	// flow works without them but mirrors the browser).
	seed := teleagentAuthBase + "/master-auth?client_id=" + url.QueryEscape(teleagentClientID) +
		"&redirect_uri=" + url.QueryEscape(teleagentRedirectURI())
	if _, body, err := teleagentAuthDo(ctx, client, http.MethodGet, seed, nil, nil); err == nil {
		_, _, _ = teleagentUPMSCode(body) // drain; HTML page → envelope parse fails harmlessly
	}

	// Step 1-3: slider captcha.
	verification, err := teleagentSolveCaptcha(ctx, client)
	if err != nil {
		return "", fmt.Errorf("滑块验证失败: %w", err)
	}

	// Step 4: server RSA key.
	_, body, err := teleagentAuthDo(ctx, client, http.MethodGet,
		teleagentAuthBase+teleagentRsaKeyPath, nil, nil)
	if err != nil {
		return "", fmt.Errorf("获取登录公钥失败: %w", err)
	}
	if bc, msg, e := teleagentUPMSCode(body); e == nil && bc != "10980001" {
		return "", fmt.Errorf("获取登录公钥失败 (code %s): %s", bc, msg)
	}
	var rsaResp struct {
		Data struct {
			PublicKey string `json:"publicKey"`
			KeyID     string `json:"keyId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &rsaResp); err != nil {
		return "", fmt.Errorf("解析登录公钥失败: %w", err)
	}
	der, err := base64.StdEncoding.DecodeString(rsaResp.Data.PublicKey)
	if err != nil {
		return "", fmt.Errorf("解析登录公钥失败: %w", err)
	}
	pubAny, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return "", fmt.Errorf("解析登录公钥失败: %w", err)
	}
	serverPub, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return "", errors.New("登录公钥类型异常")
	}

	// Client RSA keypair (publicKey field; the server never uses it for the
	// balance flow but the request is rejected without it).
	clientKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	spki, err := x509.MarshalPKIXPublicKey(&clientKey.PublicKey)
	if err != nil {
		return "", err
	}

	// Step 5: seal the password (AES-GCM + RSA-OAEP key wrap).
	aesKey := make([]byte, 16)
	iv := make([]byte, 12)
	if _, err := rand.Read(aesKey); err != nil {
		return "", err
	}
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	ts := time.Now().UnixMilli()
	reqID := teleagentUUID()
	aad := fmt.Sprintf("loginName=%s&keyId=%s&timestamp=%d&requestId=%s&clientId=%s",
		username, rsaResp.Data.KeyID, ts, reqID, teleagentClientID)
	gcm, err := cipher.NewGCM(func() cipher.Block {
		b, _ := aes.NewCipher(aesKey)
		return b
	}())
	if err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, iv, []byte(password), []byte(aad))
	ct, tag := sealed[:len(sealed)-16], sealed[len(sealed)-16:]
	encKI, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, serverPub, append(append([]byte{}, aesKey...), iv...), nil)
	if err != nil {
		return "", err
	}

	// Step 6: accountNameLogin. captchaCheckResult MUST be the object form —
	// a bare encrypted string fails the backend JSON bind (10980005/500).
	loginBody, _ := json.Marshal(teleagentLoginBody{
		LoginName:          username,
		KeyID:              rsaResp.Data.KeyID,
		Timestamp:          ts,
		RequestID:          reqID,
		RedirectURI:        teleagentRedirectURI(),
		ClientID:           teleagentClientID,
		EncryptedKeyIv:     base64.StdEncoding.EncodeToString(encKI),
		Ciphertext:         base64.StdEncoding.EncodeToString(ct),
		Tag:                base64.StdEncoding.EncodeToString(tag),
		InvitationCode:     "",
		CaptchaCheckResult: &teleagentCaptchaCheckResult{CaptchaVerification: verification},
		PublicKey:          base64.StdEncoding.EncodeToString(spki),
	})
	_, body, err = teleagentAuthDo(ctx, client, http.MethodPost,
		teleagentAuthBase+teleagentLoginPath, bytes.NewReader(loginBody),
		map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return "", fmt.Errorf("登录请求失败: %w", err)
	}
	var login teleagentLoginResp
	if err := json.Unmarshal(body, &login); err != nil {
		return "", fmt.Errorf("解析登录响应失败: %w", err)
	}
	bc, msg, _ := teleagentUPMSCode(body)
	if bc != "10980001" {
		switch bc {
		case "10980039":
			return "", fmt.Errorf("用户名或密码不正确")
		case "10980004":
			return "", fmt.Errorf("图形验证错误 (captcha 未通过)")
		case "10980049":
			return "", fmt.Errorf("首次登录需重置密码, 请先在网页端完成")
		case "10980005":
			return "", fmt.Errorf("服务端繁忙 (%s), 请稍后重试", msg)
		default:
			return "", fmt.Errorf("登录失败 (code %s): %s", bc, msg)
		}
	}
	if login.Data.RedirectURI == "" {
		return "", errors.New("登录成功但未返回回跳地址")
	}

	// Step 7: walk the redirect chain — it exchanges operToken for the
	// agent-portal operationToken cookie and lands on the points page.
	if _, _, err := teleagentAuthDo(ctx, client, http.MethodGet, login.Data.RedirectURI, nil, nil); err != nil {
		return "", fmt.Errorf("登录回跳失败: %w", err)
	}
	if tok := teleagentTokenFromJar(jar); tok != "" {
		return tok, nil
	}
	return "", errors.New("登录成功但未获取到 Token (operationToken 缺失)")
}

// teleagentTokenFromJar digs the portal token out of the redirect chain's
// cookie jar: prefer the operationToken cookie on the agent host, fall back
// to any "Em9xR4:"-prefixed cookie value (tenant-prefixed JWT shape).
func teleagentTokenFromJar(jar *cookiejar.Jar) string {
	for _, u := range []*url.URL{
		{Scheme: "https", Host: "agent.teleai.com.cn", Path: "/"},
		{Scheme: "https", Host: "www.teleai.com.cn", Path: "/"},
	} {
		for _, c := range jar.Cookies(u) {
			if c.Name == "operationToken" && strings.HasPrefix(c.Value, "Em9xR4:") {
				return c.Value
			}
		}
	}
	for _, u := range []*url.URL{
		{Scheme: "https", Host: "agent.teleai.com.cn", Path: "/"},
		{Scheme: "https", Host: "www.teleai.com.cn", Path: "/"},
	} {
		for _, c := range jar.Cookies(u) {
			if strings.HasPrefix(c.Value, "Em9xR4:") {
				return c.Value
			}
		}
	}
	return ""
}

// portalToken returns the credential for the next portal call. With a
// username configured it drives the auto-login (password in the cookie slot,
// cached per provider ID); without one it is the plain token mode.
func (p *teleagent) portalToken(ctx context.Context, force bool) (string, error) {
	username := strings.TrimSpace(p.cfg.Workspace)
	if username == "" {
		tok := teleagentToken(p.cfg.Cookie)
		if tok == "" {
			return "", errors.New("未配置登录 Token (x-token)")
		}
		return tok, nil
	}
	password := p.cfg.Cookie
	if password == "" {
		return "", errors.New("未配置登录密码")
	}
	teleagentMu.Lock()
	sess := teleagentCache[p.cfg.ID]
	teleagentMu.Unlock()
	if !force && sess != nil && time.Since(sess.mintedAt) < 24*time.Hour {
		return sess.token, nil
	}
	tok, err := teleagentAccountLogin(ctx, username, password)
	if err != nil {
		if sess != nil && !force {
			return sess.token, nil // degrade to the cached token (ctyun pattern)
		}
		return "", err
	}
	teleagentMu.Lock()
	teleagentCache[p.cfg.ID] = &teleagentSession{token: tok, mintedAt: time.Now()}
	teleagentMu.Unlock()
	return tok, nil
}

// autoLogin reports whether this instance runs in account-password mode.
func (p *teleagent) autoLogin() bool { return strings.TrimSpace(p.cfg.Workspace) != "" }
