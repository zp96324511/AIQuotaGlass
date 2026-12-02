package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aiquotaglass/internal/config"
)

// openCodeGoStatusBody is a real /console/api/go/status payload (values are
// quoted strings, meters live under access.meters).
const openCodeGoStatusBody = `{"subscriberUserId":"acc_test","product":"go","renewalProduct":"go",
"renewalCurrency":"usd","useBalance":false,"cancelAtPeriodEnd":false,"resumability":"renewing",
"access":{"startsAt":"2026-11-03T16:17:39.000Z","endsAt":"2026-12-03T16:17:39.000Z",
"cancelAtPeriodEnd":false,
"meters":{
"fiveHour":{"startsAt":"2026-11-04T06:01:12.000Z","resetsAt":"2026-11-04T11:01:12.000Z","limitMicroCents":"1200000000","usedMicroCents":"52847276"},
"week":{"startsAt":"2026-11-02T00:00:00.000Z","resetsAt":"2026-11-09T00:00:00.000Z","limitMicroCents":"3000000000","usedMicroCents":"146091104"},
"month":{"resetsAt":"2026-12-03T16:17:39.000Z","limitMicroCents":"6000000000","usedMicroCents":"146091104"}}},
"upgradePrice":{"amountMicroCents":"3024000000","currency":"usd"}}`

const openCodeGoSummaryBody = `{"totalRequests":"700","totalInputTokens":"4070771",
"totalOutputTokens":"571206","totalCacheReadTokens":"66568192","totalCacheWrite5mTokens":"0",
"totalCacheWrite1hTokens":"0","totalCostMicroCents":"207221426","services":[]}`

func floatEqual(left, right float64) bool {
	diff := left - right
	if diff < 0 {
		diff = -diff
	}
	return diff <= 1e-9
}

func decodeGoStatus(t *testing.T, body string) goStatus {
	t.Helper()
	var st goStatus
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatalf("decode go status: %v", err)
	}
	if st.Access == nil {
		t.Fatal("access missing")
	}
	return st
}

func TestGoStatusMetersMapToWindows(t *testing.T) {
	st := decodeGoStatus(t, openCodeGoStatusBody)
	now := time.Date(2026, 11, 4, 7, 0, 0, 0, time.UTC)

	fiveHour := meterWindow("5h", "5小时", st.Access.Meters.FiveHour, now)
	week := meterWindow("weekly", "本周", st.Access.Meters.Week, now)
	month := meterWindow("monthly", "本月", st.Access.Meters.Month, now)

	if got, want := fiveHour.Percent, 52847276.0/1200000000.0*100; !floatEqual(got, want) {
		t.Fatalf("5h percent = %v, want %v", got, want)
	}
	if got, want := fiveHour.ResetInSec, int64(4*3600+1*60+12); got != want {
		t.Fatalf("5h resetInSec = %d, want %d", got, want)
	}
	if got, want := week.Percent, 146091104.0/3000000000.0*100; !floatEqual(got, want) {
		t.Fatalf("weekly percent = %v, want %v", got, want)
	}
	if got, want := month.Percent, 146091104.0/6000000000.0*100; !floatEqual(got, want) {
		t.Fatalf("monthly percent = %v, want %v", got, want)
	}
	for _, w := range []WindowStatus{fiveHour, week, month} {
		if w.Status != "ok" {
			t.Fatalf("%s status = %q, want ok", w.Key, w.Status)
		}
	}
}

// A meter without a published limit reads as unlimited; a reset window in the
// past must not produce a negative countdown.
func TestMeterWindowEdgeCases(t *testing.T) {
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	unlimited := meterWindow("5h", "5小时", goMeter{UsedMicroCents: 100}, now)
	if unlimited.Percent != -1 {
		t.Fatalf("no-limit percent = %v, want -1", unlimited.Percent)
	}
	if unlimited.ResetInSec != -1 {
		t.Fatalf("missing resetsAt must yield -1, got %d", unlimited.ResetInSec)
	}
	past := meterWindow("weekly", "本周", goMeter{
		LimitMicroCents: 100, UsedMicroCents: 50,
		ResetsAt: "2026-11-04T11:00:00.000Z",
	}, now)
	if past.ResetInSec != 0 {
		t.Fatalf("past resetsAt must clamp to 0, got %d", past.ResetInSec)
	}
}

func TestParseUsageSummary(t *testing.T) {
	d, err := parseUsageSummary([]byte(openCodeGoSummaryBody))
	if err != nil {
		t.Fatalf("parseUsageSummary: %v", err)
	}
	if got, want := d.Requests, 700; got != want {
		t.Fatalf("requests = %d, want %d", got, want)
	}
	if got, want := d.Cost, 207221426.0/1e8; !floatEqual(got, want) {
		t.Fatalf("cost = %v, want %v", got, want)
	}
	wantHit := 66568192.0 / (4070771.0 + 66568192.0) * 100
	if got := d.CacheHit; !floatEqual(got, wantHit) {
		t.Fatalf("cacheHit = %v, want %v", got, wantHit)
	}
}

func TestParseUsageSummaryRequiresData(t *testing.T) {
	for _, body := range []string{
		`{"totalRequests":"0","totalInputTokens":"0","totalCacheReadTokens":"0"}`,
		`not json`,
	} {
		if _, err := parseUsageSummary([]byte(body)); err == nil {
			t.Fatalf("summary %q must return an error, not a valid zero detail", body)
		}
	}
}

// flexInt64 must accept both the quoted and the numeric JSON encodings so a
// server-side serialization change cannot break the parse.
func TestFlexInt64AcceptsStringAndNumber(t *testing.T) {
	var v struct {
		A flexInt64 `json:"a"`
		B flexInt64 `json:"b"`
		C flexInt64 `json:"c"`
	}
	if err := json.Unmarshal([]byte(`{"a":"123456789012","b":42,"c":null}`), &v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v.A != 123456789012 || v.B != 42 || v.C != 0 {
		t.Fatalf("got %d/%d/%d", v.A, v.B, v.C)
	}
}

func TestCookieHeaderNormalization(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"st_abc", "__Host-console_session=st_abc"},
		{"__Host-console_session=st_abc", "__Host-console_session=st_abc"},
		{"oc_vid=1; __Host-console_session=st_abc", "oc_vid=1; __Host-console_session=st_abc"},
		{"auth=Fe26.2**xyz", "auth=Fe26.2**xyz"},
		{"Fe26.2**xyz", "auth=Fe26.2**xyz"},
	}
	for _, c := range cases {
		p := &openCodeGo{cfg: config.ProviderConfig{Cookie: c.in}}
		if got := p.cookieHeader(); got != c.want {
			t.Fatalf("cookieHeader(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestQueryAgainstConsoleAPI exercises the whole flow: workspace discovery,
// the x-org-id header, meter mapping and the optional 24h detail summary.
func TestQueryAgainstConsoleAPI(t *testing.T) {
	var sawOrgHeader, sawCookie bool
	mux := http.NewServeMux()
	mux.HandleFunc("/console/api/orgs", func(w http.ResponseWriter, r *http.Request) {
		sawCookie = strings.Contains(r.Header.Get("Cookie"), "__Host-console_session=st_abc")
		_, _ = w.Write([]byte(`[{"id":"wrk_test","name":"Default","blocked":false}]`))
	})
	mux.HandleFunc("/console/api/go/status", func(w http.ResponseWriter, r *http.Request) {
		sawOrgHeader = r.Header.Get("x-org-id") == "wrk_test"
		_, _ = w.Write([]byte(openCodeGoStatusBody))
	})
	mux.HandleFunc("/console/api/usage/summary", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-org-id") != "wrk_test" {
			t.Errorf("summary request without x-org-id")
		}
		_, _ = w.Write([]byte(openCodeGoSummaryBody))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := &openCodeGo{
		cfg: config.ProviderConfig{
			ID: "acct1", Name: "OpenCode Go", Workspace: "",
			Cookie: "st_abc", Detail: config.ProviderDetailCfg{ShowUsageDetail: true},
		},
		client: srv.Client(),
		base:   srv.URL,
		now:    func() time.Time { return time.Date(2026, 11, 4, 7, 0, 0, 0, time.UTC) },
	}

	res, err := p.Query(context.Background())
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if !sawCookie {
		t.Fatal("session cookie was not sent")
	}
	if !sawOrgHeader {
		t.Fatal("x-org-id header missing on go/status")
	}
	if len(res.Windows) != 3 {
		t.Fatalf("windows = %d, want 3", len(res.Windows))
	}
	if res.Windows[0].Key != "5h" || res.Windows[1].Key != "weekly" || res.Windows[2].Key != "monthly" {
		t.Fatalf("unexpected window order: %+v", res.Windows)
	}
	if res.Detail == nil || res.Detail.Requests != 700 {
		t.Fatalf("detail = %+v, want 700 requests", res.Detail)
	}
	if res.Error != "" {
		t.Fatalf("unexpected error %q", res.Error)
	}
}

// An expired console session answers 401 {"_tag":"Unauthorized"}; the card must
// report a cookie problem instead of a parse failure.
func TestQueryReportsExpiredSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"_tag":"Unauthorized"}`))
	}))
	defer srv.Close()

	p := &openCodeGo{
		cfg:    config.ProviderConfig{ID: "a", Workspace: "wrk_test", Cookie: "st_expired"},
		client: srv.Client(),
		base:   srv.URL,
		now:    time.Now,
	}
	res, err := p.Query(context.Background())
	if err == nil {
		t.Fatal("expected an error for an expired session")
	}
	if !strings.Contains(res.Error, "Cookie") {
		t.Fatalf("error = %q, want a cookie hint", res.Error)
	}
	if res.ErrorInfo == nil || res.ErrorInfo.StatusCode != http.StatusUnauthorized {
		t.Fatalf("errorInfo = %+v, want 401", res.ErrorInfo)
	}
}
