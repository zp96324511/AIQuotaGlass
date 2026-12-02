package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"aiquotaglass/internal/config"
)

// 商汤小浣熊 (xiaohuanxiong.com) is a points-based office/agent product: the
// account holds a pooled points balance (daily grant + monthly quota + reward
// + top-up packs) instead of request/time windows. The web console reads it
// from GET /api/web/points/v1/balance, authenticated with the same JWT the
// site stores in the xhx_token cookie (Authorization: Bearer, ~30 day TTL).
// The balance is rendered as a points window against a 10000-point reference
// (roughly the monthly quota scale), mirroring the DeepSeek balance pattern.
const (
	xiaohuanxiongBaseURL         = "https://xiaohuanxiong.com"
	xiaohuanxiongBalancePath     = "/api/web/points/v1/balance"
	xiaohuanxiongEntitlementPath = "/api/web/auth/v1/entitlement_info"
	xiaohuanxiongBillsPath       = "/api/web/points/v2/bills"
	// xiaohuanxiongPointsRef is the display reference for the balance bar:
	// >=10000 points reads as full, 0 as depleted. 100 (the currency-scale
	// default) would be meaningless here — the daily grant alone is 500.
	xiaohuanxiongPointsRef = 10000
	// Ledger pagination for today's consumption: newest-first pages of 50,
	// followed via the `cursor` query param until entries predate today.
	xiaohuanxiongBillsPageSize = 50
	xiaohuanxiongBillsMaxPages = 20
	xiaohuanxiongUA            = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/138.0.0.0 Safari/537.36"
)

type xiaohuanxiong struct {
	cfg    config.ProviderConfig
	client *http.Client
}

// init registers the 小浣熊 adapter with the provider registry.
func init() {
	Register(
		"xiaohuanxiong",
		"商汤小浣熊",
		"商汤小浣熊积分余额 (Token 查询)",
		newXiaohuanxiong,
		ProviderField{
			Key: "help", Kind: "help",
			Label: "如何获取配置信息:\n" +
				"1. 浏览器登录 https://xiaohuanxiong.com (小浣熊网页版)\n" +
				"2. F12 打开开发者工具 → Application(应用) → Cookies → https://xiaohuanxiong.com\n" +
				"3. 复制 xhx_token 的值 (eyJ 开头的 JWT), 填入上方「登录 Token」\n" +
				"   (也可在 Network 任一 /api/web/ 请求的 Authorization 头里复制 Bearer 后那段)\n" +
				"4. Token 有效期约 30 天, 失效后重新登录网页版再取一次\n" +
				"5. 进度按 10000 积分参考线换算 (≥10000 满血, 0 耗尽);\n" +
				"   鼠标悬停进度条查看真实可用积分",
		},
		ProviderField{Key: "cookie", Label: "登录 Token (xhx_token)", Kind: "password", Required: true, Placeholder: "eyJ 开头的 JWT (cookie xhx_token)"},
		ProviderField{Key: "detail.showUsageDetail", Label: "查询今日积分消耗 (积分明细)", Kind: "checkbox"},
	)
	RegisterWindows("xiaohuanxiong", "balance")
}

func newXiaohuanxiong(cfg config.ProviderConfig) (Provider, error) {
	return &xiaohuanxiong{
		cfg:    cfg,
		client: &http.Client{Timeout: 15 * time.Second},
	}, nil
}

func (p *xiaohuanxiong) ID() string   { return p.cfg.ID }
func (p *xiaohuanxiong) Name() string { return p.cfg.Name }

func (p *xiaohuanxiong) Query(ctx context.Context) (*Result, error) {
	res := &Result{
		ProviderID:   p.cfg.ID,
		ProviderName: p.cfg.Name,
		UpdatedAt:    time.Now().Format("15:04:05"),
	}

	token := xiaohuanxiongToken(p.cfg.Cookie)
	if token == "" {
		res.Error = "未配置登录 Token (xhx_token)"
		return res, fmt.Errorf("xiaohuanxiong: missing token")
	}

	balanceURL := xiaohuanxiongBaseURL + xiaohuanxiongBalancePath
	body, status, err := p.get(ctx, balanceURL, token)
	if err != nil {
		res.Error = fmt.Sprintf("查询失败: %v", err)
		return res, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		res.Error = "Token 无效或已过期 (重新登录网页版获取)"
		res.ErrorInfo = httpErrorInfo(http.MethodGet, balanceURL, status, body)
		return res, fmt.Errorf("xiaohuanxiong auth failed: HTTP %d", status)
	}
	if status != http.StatusOK {
		res.Error = fmt.Sprintf("查询失败: HTTP %d", status)
		res.ErrorInfo = httpErrorInfo(http.MethodGet, balanceURL, status, body)
		return res, fmt.Errorf("xiaohuanxiong status %d", status)
	}
	available, ownerType, err := parseXiaohuanxiongBalance(body)
	if err != nil {
		res.Error = fmt.Sprintf("解析积分数据失败: %v", err)
		res.ErrorInfo = httpErrorInfo(http.MethodGet, balanceURL, status, body)
		return res, err
	}
	res.Windows = []WindowStatus{balanceWindowRef(available, "积分", "可用积分", xiaohuanxiongPointsRef)}

	// Optional detail is best-effort: plan tier/expiry from entitlement_info
	// and today's consumption from the points ledger. Failures keep the
	// balance result intact (the card only loses its detail lines).
	now := time.Now()
	var detail *UsageDetail
	entURL := xiaohuanxiongBaseURL + xiaohuanxiongEntitlementPath
	if entBody, entStatus, entErr := p.get(ctx, entURL, token); entErr == nil && entStatus == http.StatusOK {
		if tier, expiresAt, expiresInSec, perr := parseXiaohuanxiongEntitlement(entBody, now); perr == nil {
			detail = &UsageDetail{
				GroupName:    xiaohuanxiongPlanName(ownerType, tier),
				ExpiresAt:    expiresAt,
				ExpiresInSec: expiresInSec,
			}
		}
	}
	if p.cfg.Detail.ShowUsageDetail {
		if sum, ok := p.queryTodayConsume(ctx, token, now); ok {
			if detail == nil {
				detail = &UsageDetail{}
			}
			detail.TodayPoints = sum
		}
	}
	// TodayPoints is display-only: the balance percent already rises with
	// consumption, so activity sorting needs no detail-metrics marker here.
	res.Detail = detail
	return res, nil
}

// get performs an authenticated console GET, returning body/status so callers
// can build ErrorInfo. The JWT alone is sufficient (verified without cookies);
// the platform/language headers mirror the web console's requests.
func (p *xiaohuanxiong) get(ctx context.Context, reqURL, token string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-client-platform", "web")
	req.Header.Set("x-raccoon-language", "zh")
	req.Header.Set("User-Agent", xiaohuanxiongUA)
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

// queryTodayConsume sums today's consumption from the expense ledger. Pages
// are newest-first; pagination stops once an entry predates local midnight
// (or after xiaohuanxiongBillsMaxPages as a safety cap). Best-effort: returns
// (sumSoFar, anyPageSucceeded).
func (p *xiaohuanxiong) queryTodayConsume(ctx context.Context, token string, now time.Time) (float64, bool) {
	var sum float64
	cursor := ""
	fetched := false
	for page := 0; page < xiaohuanxiongBillsMaxPages; page++ {
		reqURL := xiaohuanxiongBaseURL + xiaohuanxiongBillsPath +
			"?paging.limit=" + strconv.Itoa(xiaohuanxiongBillsPageSize) + "&type=expense"
		if cursor != "" {
			reqURL += "&cursor=" + url.QueryEscape(cursor)
		}
		body, status, err := p.get(ctx, reqURL, token)
		if err != nil || status != http.StatusOK {
			return sum, fetched
		}
		items, hasMore, next, err := parseXiaohuanxiongBills(body)
		if err != nil {
			return sum, fetched
		}
		fetched = true
		daySum, reachedOlder := sumXiaohuanxiongTodayConsume(items, now)
		sum += daySum
		if reachedOlder || !hasMore || next == "" {
			break
		}
		cursor = next
	}
	return sum, fetched
}

// xiaohuanxiongToken normalizes the configured credential: trims whitespace
// and accepts a pasted "Bearer <jwt>" header value as well as the raw JWT.
func xiaohuanxiongToken(raw string) string {
	t := strings.TrimSpace(raw)
	if len(t) >= 7 && strings.EqualFold(t[:7], "bearer ") {
		t = strings.TrimSpace(t[7:])
	}
	return t
}

// xiaohuanxiongPlanName composes the plan label shown in the card meta line,
// e.g. "个人升级版". owner_type comes from the balance payload ("users" for
// personal accounts); tier from entitlement_info's office.pro_enable.
func xiaohuanxiongPlanName(ownerType, tier string) string {
	switch ownerType {
	case "users":
		return "个人" + tier
	case "":
		return tier
	default:
		return "企业" + tier
	}
}

// xiaohuanxiongEnvelope is the console's uniform response wrapper.
type xiaohuanxiongEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func decodeXiaohuanxiongEnvelope(body []byte) (json.RawMessage, error) {
	var env xiaohuanxiongEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if env.Code != 0 {
		return nil, fmt.Errorf("接口返回错误 (code %d): %s", env.Code, env.Message)
	}
	return env.Data, nil
}

// parseXiaohuanxiongBalance extracts the pooled available points and the
// owner type from /api/web/points/v1/balance.
func parseXiaohuanxiongBalance(body []byte) (float64, string, error) {
	data, err := decodeXiaohuanxiongEnvelope(body)
	if err != nil {
		return 0, "", err
	}
	var payload struct {
		AvailablePoints any    `json:"available_points"`
		OwnerType       string `json:"owner_type"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return 0, "", fmt.Errorf("invalid balance data: %w", err)
	}
	points, ok := valueAsFloat(payload.AvailablePoints)
	if !ok {
		return 0, "", fmt.Errorf("invalid available_points value")
	}
	return points, payload.OwnerType, nil
}

// parseXiaohuanxiongEntitlement extracts the office plan tier and expiry from
// /api/web/auth/v1/entitlement_info (data.office; the sibling data.code block
// belongs to a different product and is ignored).
func parseXiaohuanxiongEntitlement(body []byte, now time.Time) (tier, expiresAt string, expiresInSec int64, err error) {
	data, err := decodeXiaohuanxiongEnvelope(body)
	if err != nil {
		return "", "", 0, err
	}
	var payload struct {
		Office struct {
			ProEnable      bool   `json:"pro_enable"`
			ProExpiredTime string `json:"pro_expired_time"`
		} `json:"office"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return "", "", 0, fmt.Errorf("invalid entitlement data: %w", err)
	}
	tier = "免费版"
	if payload.Office.ProEnable {
		tier = "升级版"
	}
	if payload.Office.ProExpiredTime != "" {
		if ts, perr := time.Parse(time.RFC3339, payload.Office.ProExpiredTime); perr == nil {
			expiresAt = ts.Format("2006-01-02")
			if sec := int64(ts.Sub(now).Seconds()); sec > 0 {
				expiresInSec = sec
			}
		}
	}
	return tier, expiresAt, expiresInSec, nil
}

// xiaohuanxiongBill is one points-ledger entry. Consumption carries negative
// points, grants positive ones; created_at is RFC3339 with a +08:00 offset.
type xiaohuanxiongBill struct {
	Points    float64 `json:"points"`
	CreatedAt string  `json:"created_at"`
}

// parseXiaohuanxiongBills decodes one page of /api/web/points/v2/bills.
func parseXiaohuanxiongBills(body []byte) (items []xiaohuanxiongBill, hasMore bool, nextCursor string, err error) {
	data, err := decodeXiaohuanxiongEnvelope(body)
	if err != nil {
		return nil, false, "", err
	}
	var payload struct {
		Items      []xiaohuanxiongBill `json:"items"`
		HasMore    bool                `json:"has_more"`
		NextCursor string              `json:"next_cursor"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, false, "", fmt.Errorf("invalid bills data: %w", err)
	}
	return payload.Items, payload.HasMore, payload.NextCursor, nil
}

// sumXiaohuanxiongTodayConsume adds up today's consumption (negative points)
// from a newest-first ledger page, using the local calendar day. reachedOlder
// reports that the page contained entries before today's midnight, so
// pagination can stop. Unparseable timestamps are skipped defensively.
func sumXiaohuanxiongTodayConsume(items []xiaohuanxiongBill, now time.Time) (sum float64, reachedOlder bool) {
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	for _, it := range items {
		ts, err := time.Parse(time.RFC3339, it.CreatedAt)
		if err != nil {
			continue
		}
		if ts.Before(todayStart) {
			reachedOlder = true
			continue
		}
		if it.Points < 0 {
			sum += -it.Points
		}
	}
	return sum, reachedOlder
}
