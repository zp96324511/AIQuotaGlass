package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"aiquotaglass/internal/config"
)

// 电信星辰智能体 (agent.teleai.com.cn) is 中国电信's agent product with a
// pooled points balance instead of request/time windows: daily login grants,
// monthly gifts, campaign rewards and top-up packs each form an active pool,
// and consumption deducts from the pools in order. The web portal reads it
// from GET /meter/super-agent/user/portal/points/detail, authenticated with
// the x-token header (tenant-prefixed JWT, "Em9xR4:eyJ...", ~30 day TTL);
// the userid header and cookies are NOT required (verified 2026-12-02).
// Two credential modes are supported:
//   - token mode: the x-token pasted into the cookie slot is used as-is;
//   - auto-login mode (workspace + password): the provider drives the
//     master-auth account-password login (slider captcha + RSA/AES-GCM
//     sealed password, see teleagent_login.go), caches the minted token in
//     memory and re-logs-in on a 401 — no manual re-paste for the token's
//     ~30-day lifetime.
// The balance window maps against the real pool total (sum of active pools'
// totalQuota — the API reports it verbatim as the aggregated group item), so
// the percent tracks actual depletion and the total grows as grants land.
// When no pool reports a total the window falls back to the 10000-point
// display reference, mirroring the 小浣熊 pattern.
const (
	teleagentBaseURL      = "https://agent.teleai.com.cn"
	teleagentPointsPath   = "/meter/super-agent/user/portal/points/detail"
	teleagentUsageSumPath = "/meter/super-agent/user/portal/usage/summary"
	// teleagentPointsRef is the fallback display reference when no active
	// pool reports a totalQuota (all pools expired / empty account): points
	// are then mapped against 10000 积分 like the 小浣熊 balance window.
	teleagentPointsRef = 10000
	// Effective windows carry "2006-01-02 15:04:05" timestamps (Beijing
	// time); parsed in local time, which matches for CST users.
	teleagentTimeLayout = "2006-01-02 15:04:05"
	teleagentUA         = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"
)

type teleagent struct {
	cfg    config.ProviderConfig
	client *http.Client
}

// init registers the 电信星辰智能体 adapter with the provider registry.
func init() {
	Register(
		"teleagent",
		"电信星辰智能体",
		"电信星辰智能体积分余额 (Token 查询)",
		newTeleagent,
		ProviderField{
			Key: "help", Kind: "help",
			Label: "如何获取配置信息 (两种模式二选一):\n" +
				"【模式A·账号密码自动登录 (推荐)】\n" +
				"1. 用户名 = 星辰智能体账号登录名\n" +
				"2. 密码 = 账号登录密码, 填入下方「登录密码」(本地 DPAPI 加密存储)\n" +
				"3. 登录会话由后端自动维护: 自动完成滑块验证与登录,\n" +
				"   Token 过期 (约 30 天) 后自动重新登录, 密码不改则长期免维护\n" +
				"【模式B·手动 Token】\n" +
				"1. 浏览器登录 https://agent.teleai.com.cn (电信星辰超级智能体网页版)\n" +
				"2. F12 打开开发者工具 → Network(网络) → 刷新页面\n" +
				"3. 点开 meter/super-agent/user/portal/points/detail 请求,\n" +
				"   在 Request Headers 复制 x-token 的值 (Em9xR4:eyJ 开头), 填入「登录 Token」\n" +
				"4. Token 有效期约 30 天, 失效后重新登录网页版再取一次\n" +
				"※ 两种模式都按当前有效积分池总额换算进度 (积分池随每日登录/月度赠礼增长);\n" +
				"  池数据缺失时按 10000 积分参考线; 悬停进度条查看真实可用积分",
		},
		ProviderField{Key: "workspace", Label: "用户名 (填则启用自动登录)", Kind: "text", Placeholder: "星辰智能体账号登录名"},
		ProviderField{Key: "cookie", Label: "登录密码 / 登录 Token", Kind: "password", Required: true, Placeholder: "填了用户名=密码; 否则=Em9xR4:eyJ 开头的 x-token"},
		ProviderField{Key: "detail.showUsageDetail", Label: "查询今日用量统计 (积分消耗)", Kind: "checkbox"},
	)
	RegisterWindows("teleagent", "balance")
}

func newTeleagent(cfg config.ProviderConfig) (Provider, error) {
	return &teleagent{
		cfg:    cfg,
		client: &http.Client{Timeout: 15 * time.Second},
	}, nil
}

func (p *teleagent) ID() string   { return p.cfg.ID }
func (p *teleagent) Name() string { return p.cfg.Name }

func (p *teleagent) Query(ctx context.Context) (*Result, error) {
	res := &Result{
		ProviderID:   p.cfg.ID,
		ProviderName: p.cfg.Name,
		UpdatedAt:    time.Now().Format("15:04:05"),
	}

	token, err := p.portalToken(ctx, false)
	if err != nil {
		res.Error = err.Error()
		return res, err
	}

	pointsURL := teleagentBaseURL + teleagentPointsPath
	body, status, gerr := p.get(ctx, pointsURL, token)
	if (status == http.StatusUnauthorized || status == http.StatusForbidden) && p.autoLogin() {
		// Token expired: force a re-login and retry once (ctyun pattern).
		if tok2, merr := p.portalToken(ctx, true); merr == nil {
			token = tok2
			body, status, gerr = p.get(ctx, pointsURL, token)
		} else {
			res.Error = fmt.Sprintf("自动登录失败: %v", merr)
			res.ErrorInfo = httpErrorInfo(http.MethodGet, pointsURL, status, body)
			return res, merr
		}
	}
	if gerr != nil {
		res.Error = fmt.Sprintf("查询失败: %v", gerr)
		return res, gerr
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		res.Error = "Token 无效或已过期 (重新登录网页版获取)"
		res.ErrorInfo = httpErrorInfo(http.MethodGet, pointsURL, status, body)
		return res, fmt.Errorf("teleagent auth failed: HTTP %d", status)
	}
	if status != http.StatusOK {
		res.Error = fmt.Sprintf("查询失败: HTTP %d", status)
		res.ErrorInfo = httpErrorInfo(http.MethodGet, pointsURL, status, body)
		return res, fmt.Errorf("teleagent status %d", status)
	}
	data, err := decodeTeleagentEnvelope(body)
	if err != nil {
		res.Error = fmt.Sprintf("解析积分数据失败: %v", err)
		res.ErrorInfo = httpErrorInfo(http.MethodGet, pointsURL, status, body)
		return res, err
	}
	payload, err := parseTeleagentPoints(data)
	if err != nil {
		res.Error = fmt.Sprintf("解析积分数据失败: %v", err)
		res.ErrorInfo = httpErrorInfo(http.MethodGet, pointsURL, status, body)
		return res, err
	}

	now := time.Now()
	total, _, earliest := teleagentAggregate(payload.Groups)
	res.Windows = teleagentWindows(payload.PointsBalance, total, now)

	// Detail is best-effort meta: account role from userRole and the earliest
	// active-pool expiry ("最早将于 N 天后到期" on the portal). TodayPoints is
	// display-only — the balance percent already rises with consumption, so
	// it does not join the activity-sort metrics (小浣熊 precedent).
	detail := &UsageDetail{GroupName: teleagentRoleName(payload.UserRole)}
	if !earliest.IsZero() {
		detail.ExpiresAt = earliest.Format("2006-01-02")
		if sec := int64(earliest.Sub(now).Seconds()); sec > 0 {
			detail.ExpiresInSec = sec
		}
	}
	if p.cfg.Detail.ShowUsageDetail {
		if todayUsed, ok := p.queryTodayUsage(ctx, token, now); ok {
			detail.TodayPoints = todayUsed
		}
	}
	res.Detail = detail
	return res, nil
}

// get performs an authenticated portal GET, returning body/status so callers
// can build ErrorInfo. The x-token header alone is sufficient (verified
// without cookies/userid); the accept/UA headers mirror the web portal.
func (p *teleagent) get(ctx context.Context, reqURL, token string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("x-token", token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", teleagentUA)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// queryTodayUsage reads today's consumption from the usage summary
// (todayPointsUsed). Best-effort: returns (0, false) on any failure so the
// card keeps the balance result intact. Note the portal's own statistics
// lag ~30 minutes.
func (p *teleagent) queryTodayUsage(ctx context.Context, token string, now time.Time) (float64, bool) {
	day := now.Format("2006-01-02")
	reqURL := teleagentBaseURL + teleagentUsageSumPath +
		"?startDate=" + day + "&endDate=" + day
	body, status, err := p.get(ctx, reqURL, token)
	if err != nil || status != http.StatusOK {
		return 0, false
	}
	data, err := decodeTeleagentEnvelope(body)
	if err != nil {
		return 0, false
	}
	var payload struct {
		TodayPointsUsed float64 `json:"todayPointsUsed"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return 0, false
	}
	return payload.TodayPointsUsed, true
}

// teleagentToken normalizes the configured credential: trims whitespace and
// accepts a pasted "Bearer <token>" header value as well as the raw token.
func teleagentToken(raw string) string {
	t := strings.TrimSpace(raw)
	if len(t) >= 7 && strings.EqualFold(t[:7], "bearer ") {
		t = strings.TrimSpace(t[7:])
	}
	return t
}

// teleagentEnvelope is the portal's uniform response wrapper. code is 200 on
// success (a JSON number) but error responses use string codes ("4001"), so
// it is matched textually after stripping quotes.
type teleagentEnvelope struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func decodeTeleagentEnvelope(body []byte) (json.RawMessage, error) {
	var env teleagentEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	code := strings.Trim(strings.TrimSpace(string(env.Code)), `"`)
	if code != "200" {
		if code == "" {
			return nil, fmt.Errorf("接口返回错误: %s", env.Message)
		}
		return nil, fmt.Errorf("接口返回错误 (code %s): %s", code, env.Message)
	}
	return env.Data, nil
}

// teleagentPool is one points pool of the "有效积分" section. An aggregated
// top-level item's totalQuota/usedQuota already equal the sum of its
// subItems (the 积分福利社 roll-up), so subItems need no separate summing.
type teleagentPool struct {
	Name         string          `json:"name"`
	Status       string          `json:"status"` // "consuming" | "active" | ...
	TotalQuota   float64         `json:"totalQuota"`
	UsedQuota    float64         `json:"usedQuota"`
	Balance      float64         `json:"balance"`
	EffectiveEnd string          `json:"effectiveEnd"`
	IsAggregated bool            `json:"isAggregated"`
	IsExpired    bool            `json:"isExpired"`
	SubItems     []teleagentPool `json:"subItems"`
}

// teleagentGroup is one section of the points page (积分福利社 campaign, plus
// future package/top-up sections). Pools that no longer spend sit in invalid.
type teleagentGroup struct {
	Type     string          `json:"type"`
	TypeName string          `json:"typeName"`
	Active   []teleagentPool `json:"active"`
	Invalid  []teleagentPool `json:"invalid"`
}

type teleagentPointsPayload struct {
	PointsBalance float64          `json:"pointsBalance"`
	UserRole      string           `json:"userRole"`
	Groups        []teleagentGroup `json:"groups"`
}

func parseTeleagentPoints(data json.RawMessage) (teleagentPointsPayload, error) {
	var payload teleagentPointsPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return payload, fmt.Errorf("invalid points data: %w", err)
	}
	return payload, nil
}

// teleagentAggregate sums the active pools' quota across all groups. Only
// top-level active items are counted: aggregated items already sum their
// subItems, so walking subItems too would double count. Expired items and
// the invalid[] list are excluded — expired pools no longer spend. The
// earliest active-pool effectiveEnd is collected for the expiry meta line.
func teleagentAggregate(groups []teleagentGroup) (total, used float64, earliest time.Time) {
	for _, g := range groups {
		for _, it := range g.Active {
			if it.IsExpired {
				continue
			}
			total += it.TotalQuota
			used += it.UsedQuota
			if end, ok := teleagentParseTime(it.EffectiveEnd); ok {
				if earliest.IsZero() || end.Before(earliest) {
					earliest = end
				}
			}
		}
	}
	return total, used, earliest
}

// teleagentParseTime parses a portal "2006-01-02 15:04:05" timestamp in
// local time.
func teleagentParseTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	ts, err := time.ParseInLocation(teleagentTimeLayout, s, time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}

// teleagentWindows builds the single "balance" window. With a positive pool
// total the window keeps the real consumption ratio (Percent=used/total) but
// carries the AVAILABLE points in Used, matching the "可用积分" label — the
// frontend renders balance windows with `Used: <fmtBalance(Used, Unit)>`, so
// parking the used amount there would show the spent points as if they were
// remaining. Total stays the real pool total and Unit marks points so the
// tooltip does not fall through to the "$" currency branch. ResetInSec is
// hidden because pools expire rather than reset. Without pool totals it falls
// back to the 10000-point display reference so a zero-balance account still
// reads as depleted.
func teleagentWindows(available, total float64, now time.Time) []WindowStatus {
	if total > 0 {
		used := total - available
		if used < 0 {
			used = 0
		}
		percent := used / total * 100
		if percent > 100 {
			percent = 100
		}
		return []WindowStatus{{
			Key: "balance", Label: "可用积分", Percent: percent,
			Used: available, Total: total, Unit: "积分",
			ResetInSec: -1, Status: "ok",
		}}
	}
	return []WindowStatus{balanceWindowRef(available, "积分", "可用积分", teleagentPointsRef)}
}

// teleagentRoleName maps userRole to the card's meta-line plan label.
func teleagentRoleName(role string) string {
	switch role {
	case "INDIVIDUAL":
		return "个人版"
	case "ENTERPRISE":
		return "企业版"
	case "":
		return ""
	default:
		return role
	}
}
