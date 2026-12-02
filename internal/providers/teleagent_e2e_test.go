//go:build teleagente2e

package providers

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"aiquotaglass/internal/config"
)

// Real-account end-to-end test against the 电信星辰智能体 portal API. Run
// explicitly:
//
//	TELEAGENT_TOKEN='Em9xR4:eyJ...' go test ./internal/providers/ -tags teleagente2e -run TestTeleagentE2E -v
//
// The token comes from env so it never lands in the repo: copy the x-token
// request-header value (or the x-token cookie) from a logged-in
// https://agent.teleai.com.cn session (DevTools → Network → any
// meter/super-agent/user/portal/ request). Valid ~30 days.
func TestTeleagentE2E(t *testing.T) {
	token := os.Getenv("TELEAGENT_TOKEN")
	if token == "" {
		t.Skip("TELEAGENT_TOKEN not set")
	}
	cfg := config.ProviderConfig{
		ID: "e2e-teleagent", Type: "teleagent", Name: "星辰 E2E",
		Cookie: token,
		Detail: config.ProviderDetailCfg{ShowUsageDetail: true},
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := p.Query(ctx)
	if err != nil || res.Error != "" {
		t.Fatalf("query failed: err=%v res.Error=%q", err, res.Error)
	}
	for _, w := range res.Windows {
		fmt.Printf("  window %-8s label=%s percent=%.3f used=%.2f total=%.0f unit=%s\n",
			w.Key, w.Label, w.Percent, w.Used, w.Total, w.Unit)
	}
	// Detail is best-effort: role/expiry and today's consumption may be
	// absent without failing the query.
	if d := res.Detail; d != nil {
		fmt.Printf("  detail role=%q expiresAt=%s expiresInSec=%d todayPoints=%.2f\n",
			d.GroupName, d.ExpiresAt, d.ExpiresInSec, d.TodayPoints)
	} else {
		fmt.Println("  detail: none")
	}
}

// Auto-login end-to-end: the full account-password dance (slider captcha →
// RSA/AES-GCM sealed login → redirect chain → operationToken cookie) against
// the live master-auth service:
//
//	TELEAGENT_ACCOUNT='...' TELEAGENT_PASSWORD='...' \
//	  go test ./internal/providers/ -tags teleagente2e -run TestTeleagentAutoLoginE2E -v
//
// The minted token is verified by querying the points API with it.
func TestTeleagentAutoLoginE2E(t *testing.T) {
	account := os.Getenv("TELEAGENT_ACCOUNT")
	password := os.Getenv("TELEAGENT_PASSWORD")
	if account == "" || password == "" {
		t.Skip("TELEAGENT_ACCOUNT / TELEAGENT_PASSWORD not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	start := time.Now()
	tok, err := teleagentAccountLogin(ctx, account, password)
	if err != nil {
		t.Fatalf("auto login failed: %v", err)
	}
	fmt.Printf("  login ok in %.1fs, token len=%d prefix=%q\n",
		time.Since(start).Seconds(), len(tok), tok[:min(12, len(tok))])
	if !strings.HasPrefix(tok, "Em9xR4:") {
		t.Fatalf("token shape = %q, want Em9xR4: prefix", tok[:min(20, len(tok))])
	}
	// Query the balance with the minted token.
	cfg := config.ProviderConfig{
		ID: "e2e-teleagent-auto", Type: "teleagent", Name: "星辰 E2E 自动登录",
		Cookie: tok,
		Detail: config.ProviderDetailCfg{ShowUsageDetail: true},
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Query(ctx)
	if err != nil || res.Error != "" {
		t.Fatalf("query failed: err=%v res.Error=%q", err, res.Error)
	}
	for _, w := range res.Windows {
		fmt.Printf("  window %-8s label=%s percent=%.3f used=%.2f total=%.0f unit=%s\n",
			w.Key, w.Label, w.Percent, w.Used, w.Total, w.Unit)
	}
	if d := res.Detail; d != nil {
		fmt.Printf("  detail role=%q expiresAt=%s todayPoints=%.2f\n",
			d.GroupName, d.ExpiresAt, d.TodayPoints)
	}
}
