package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"aiquotaglass/internal/config"
)

// opencodeGoBase is the console host. The OpenCode console became an SPA in
// late 2026: the SSR pages that used to embed `rollingUsage:`/`usage.list`
// payloads were replaced by the JSON console API below, so this adapter talks
// JSON instead of scraping HTML.
const opencodeGoBase = "https://opencode.ai"

// opencodeSessionCookie is the console session cookie name. Values copied from
// DevTools ("__Host-console_session=st_...") and bare tokens ("st_...") are
// both accepted; see openCodeGo.cookieHeader.
const opencodeSessionCookie = "__Host-console_session"

// Console API paths.
const (
	opencodeOrgsPath    = "/console/api/orgs"
	opencodeGoPath      = "/console/api/go/status"
	opencodeSummaryPath = "/console/api/usage/summary?range=24h&includeLegacyKeys=true"
)

type openCodeGo struct {
	cfg    config.ProviderConfig
	client *http.Client
	// base is the console host; tests point it at an httptest server.
	base string
	// now is replaceable in tests so reset countdowns are deterministic.
	now func() time.Time
}

// init registers the OpenCode Go adapter with the provider registry, declaring
// the parameter form the settings UI renders for this type.
func init() {
	Register(
		"opencode-go",
		"OpenCode Go",
		"OpenCode Go 套餐用量 (Console API)",
		newOpenCodeGo,
		ProviderField{
			Key: "help", Kind: "help",
			Label: "如何获取配置信息:\n" +
				"1. 浏览器登录 https://opencode.ai/console (需已订阅 OpenCode Go)\n" +
				"2. 按 F12 → Application(应用) → Cookies → https://opencode.ai\n" +
				"3. 复制 __Host-console_session 的值 (st_ 开头) 填入下方 Cookie\n" +
				"   (也可从 Network 里任意 /console/api/ 请求的 Cookie 整串复制)\n" +
				"4. Workspace ID: 地址栏 /console/wrk_xxxx/ 中 wrk_ 开头的一段; 留空则自动取第一个工作区",
		},
		ProviderField{Key: "workspace", Label: "Workspace ID (可留空自动获取)", Kind: "text", Placeholder: "wrk_..."},
		ProviderField{Key: "cookie", Label: "Cookie (__Host-console_session)", Kind: "password", Required: true, Placeholder: "st_..."},
		ProviderField{Key: "detail.showUsageDetail", Label: "统计使用明细 (请求/费用/缓存命中)", Kind: "checkbox"},
	)
	RegisterWindows("opencode-go", "5h", "weekly", "monthly")
}

func newOpenCodeGo(cfg config.ProviderConfig) (Provider, error) {
	return &openCodeGo{
		cfg:    cfg,
		client: &http.Client{Timeout: 20 * time.Second},
		base:   opencodeGoBase,
		now:    time.Now,
	}, nil
}

func (p *openCodeGo) ID() string   { return p.cfg.ID }
func (p *openCodeGo) Name() string { return p.cfg.Name }

// cookieHeader normalizes the configured credential into a Cookie header. It
// accepts a full cookie string copied from DevTools (anything containing "="),
// a bare console session token ("st_..."), and the legacy Fastly auth token
// ("Fe26.2**...") that older configs still hold.
func (p *openCodeGo) cookieHeader() string {
	c := strings.TrimSpace(p.cfg.Cookie)
	c = strings.TrimPrefix(c, "auth=")
	switch {
	case c == "":
		return ""
	case strings.Contains(c, "="):
		return c
	case strings.HasPrefix(c, "Fe26."):
		return "auth=" + c
	default:
		return opencodeSessionCookie + "=" + c
	}
}

// get fetches a console JSON endpoint. org, when non-empty, is sent as the
// x-org-id header the console API requires for workspace-scoped routes. On a
// non-200 response it returns an ErrorInfo carrying the status and a
// response-body snippet for the card's request-info modal; the ErrorInfo is
// nil when the failure produced no HTTP response.
func (p *openCodeGo) get(ctx context.Context, path, org string) ([]byte, *ErrorInfo, error) {
	url := p.base + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, err
	}
	if c := p.cookieHeader(); c != "" {
		req.Header.Set("Cookie", c)
	}
	if org != "" {
		req.Header.Set("x-org-id", org)
	}
	req.Header.Set("User-Agent", "AIQuotaGlass/0.1 (+https://github.com/zp96324511/AIQuotaGlass)")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return body, httpErrorInfo(http.MethodGet, url, resp.StatusCode, body), fmt.Errorf("status %d", resp.StatusCode)
	}
	return body, nil, nil
}

// flexInt64 decodes an integer that the console API may deliver either as a
// JSON number or as a quoted string (token counts and micro-cent amounts are
// currently sent quoted, to survive JS number precision limits).
type flexInt64 int64

func (v *flexInt64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*v = 0
		return nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*v = flexInt64(n)
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("flexInt64: %w", err)
	}
	*v = flexInt64(f)
	return nil
}

// goMeter is one usage meter of the Go subscription.
type goMeter struct {
	StartsAt        string    `json:"startsAt"`
	ResetsAt        string    `json:"resetsAt"`
	LimitMicroCents flexInt64 `json:"limitMicroCents"`
	UsedMicroCents  flexInt64 `json:"usedMicroCents"`
}

// goStatus is the payload of /console/api/go/status.
type goStatus struct {
	Product  string `json:"product"`
	Access   *struct {
		StartsAt string  `json:"startsAt"`
		EndsAt   string  `json:"endsAt"`
		Meters   struct {
			FiveHour goMeter `json:"fiveHour"`
			Week     goMeter `json:"week"`
			Month    goMeter `json:"month"`
		} `json:"meters"`
	} `json:"access"`
}

// usageSummary is the payload of /console/api/usage/summary.
type usageSummary struct {
	TotalRequests        flexInt64 `json:"totalRequests"`
	TotalInputTokens     flexInt64 `json:"totalInputTokens"`
	TotalOutputTokens    flexInt64 `json:"totalOutputTokens"`
	TotalCacheReadTokens flexInt64 `json:"totalCacheReadTokens"`
	TotalCostMicroCents  flexInt64 `json:"totalCostMicroCents"`
}

// org is one console workspace from /console/api/orgs.
type org struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Blocked bool   `json:"blocked"`
}

// isAuthFailure reports whether the API rejected the session rather than the
// request, so the card shows a "cookie expired" hint instead of a parse error.
func isAuthFailure(ei *ErrorInfo) bool {
	return ei != nil && (ei.StatusCode == http.StatusUnauthorized || ei.StatusCode == http.StatusForbidden)
}

// resolveOrg returns the workspace id to query: the configured one when set,
// otherwise the first non-blocked workspace the session can see.
func (p *openCodeGo) resolveOrg(ctx context.Context) (string, *ErrorInfo, error) {
	if ws := strings.TrimSpace(p.cfg.Workspace); ws != "" {
		return ws, nil, nil
	}
	body, ei, err := p.get(ctx, opencodeOrgsPath, "")
	if err != nil {
		return "", ei, err
	}
	var list []org
	if err := json.Unmarshal(body, &list); err != nil {
		return "", ei, fmt.Errorf("parse orgs: %w", err)
	}
	for _, o := range list {
		if !o.Blocked && strings.TrimSpace(o.ID) != "" {
			return o.ID, nil, nil
		}
	}
	return "", ei, fmt.Errorf("no workspace available")
}

func (p *openCodeGo) Query(ctx context.Context) (*Result, error) {
	res := &Result{
		ProviderID:   p.cfg.ID,
		ProviderName: p.cfg.Name,
		UpdatedAt:    time.Now().Format("15:04:05"),
	}
	if p.cookieHeader() == "" {
		res.Error = "未配置 Cookie"
		return res, fmt.Errorf("cookie not configured")
	}

	now := p.now()
	org, ei, err := p.resolveOrg(ctx)
	if err != nil {
		res.Error, res.ErrorInfo = describeOpenCodeError(ei, err, "获取 Workspace 失败")
		return res, err
	}

	body, ei, err := p.get(ctx, opencodeGoPath, org)
	if err != nil {
		res.Error, res.ErrorInfo = describeOpenCodeError(ei, err, "查询失败")
		return res, err
	}
	var st goStatus
	if err := json.Unmarshal(body, &st); err != nil {
		res.Error = "解析用量数据失败"
		res.ErrorInfo = httpErrorInfo(http.MethodGet, p.base+opencodeGoPath, http.StatusOK, body)
		return res, err
	}
	if st.Access == nil {
		res.Error = "当前账号未订阅 OpenCode Go"
		res.ErrorInfo = httpErrorInfo(http.MethodGet, p.base+opencodeGoPath, http.StatusOK, body)
		return res, fmt.Errorf("no go subscription")
	}
	res.Windows = []WindowStatus{
		meterWindow("5h", "5小时", st.Access.Meters.FiveHour, now),
		meterWindow("weekly", "本周", st.Access.Meters.Week, now),
		meterWindow("monthly", "本月", st.Access.Meters.Month, now),
	}

	if p.cfg.Detail.ShowUsageDetail {
		if d, err := p.queryDetail(ctx, org); err == nil {
			res.Detail = &d
		}
	}
	return res, nil
}

// describeOpenCodeError maps a failed request to a user-facing message and
// keeps the structured ErrorInfo for the request-info modal.
func describeOpenCodeError(ei *ErrorInfo, err error, fallback string) (string, *ErrorInfo) {
	switch {
	case isAuthFailure(ei):
		return "登录已过期, 请更新 Cookie", ei
	case ei != nil && ei.StatusCode == http.StatusBadRequest:
		return "请求被拒绝 (检查 Workspace ID)", ei
	case ei != nil && ei.StatusCode != 0:
		return fmt.Sprintf("%s: 状态码 %d", fallback, ei.StatusCode), ei
	default:
		return fmt.Sprintf("%s: %v", fallback, err), ei
	}
}

// meterWindow converts one console meter into a WindowStatus. Percent is
// derived from used/limit micro-cents; ResetInSec counts down to resetsAt and
// is -1 when the API reports no reset (the UI then hides the countdown).
func meterWindow(key, label string, m goMeter, now time.Time) WindowStatus {
	w := WindowStatus{Key: key, Label: label, Status: "ok", ResetInSec: -1}
	if m.LimitMicroCents > 0 {
		w.Percent = float64(m.UsedMicroCents) / float64(m.LimitMicroCents) * 100
	} else if m.UsedMicroCents > 0 {
		// No limit published for the window: report "unlimited" like the
		// relay-panel adapters do.
		w.Percent = -1
	}
	if t, err := time.Parse(time.RFC3339, m.ResetsAt); err == nil {
		secs := int64(t.Sub(now).Seconds())
		if secs < 0 {
			secs = 0
		}
		w.ResetInSec = secs
	}
	return w
}

// queryDetail aggregates the rolling 24h usage summary.
func (p *openCodeGo) queryDetail(ctx context.Context, org string) (UsageDetail, error) {
	body, _, err := p.get(ctx, opencodeSummaryPath, org)
	if err != nil {
		return UsageDetail{}, err
	}
	return parseUsageSummary(body)
}

// parseUsageSummary builds the optional detail block from the usage summary
// endpoint. A summary without requests or tokens is treated as unavailable
// rather than a valid zero reading.
func parseUsageSummary(body []byte) (UsageDetail, error) {
	var s usageSummary
	if err := json.Unmarshal(body, &s); err != nil {
		return UsageDetail{}, fmt.Errorf("parse usage summary: %w", err)
	}
	if s.TotalRequests == 0 && s.TotalInputTokens == 0 && s.TotalCacheReadTokens == 0 {
		return UsageDetail{}, fmt.Errorf("parse usage summary: no usage records")
	}
	var d UsageDetail
	d.Requests = int(s.TotalRequests)
	// Costs are micro-cents (1e-8 USD) like the legacy SSR payload.
	d.Cost = float64(s.TotalCostMicroCents) / 1e8
	if total := float64(s.TotalInputTokens) + float64(s.TotalCacheReadTokens); total > 0 {
		d.CacheHit = float64(s.TotalCacheReadTokens) / total * 100
	}
	d.MarkUsageMetricsAvailable()
	return d, nil
}
