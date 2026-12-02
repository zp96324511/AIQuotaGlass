//go:build xiaohuanxionge2e

package providers

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"aiquotaglass/internal/config"
)

// Real-account end-to-end test against the 小浣熊 console API. Run explicitly:
//
//	XHX_TOKEN='eyJ...' go test ./internal/providers/ -tags xiaohuanxionge2e -run TestXiaohuanxiongE2E -v
//
// The token comes from env so it never lands in the repo: copy the xhx_token
// cookie from a logged-in https://xiaohuanxiong.com session (DevTools →
// Application → Cookies). Valid ~30 days.
func TestXiaohuanxiongE2E(t *testing.T) {
	token := os.Getenv("XHX_TOKEN")
	if token == "" {
		t.Skip("XHX_TOKEN not set")
	}
	cfg := config.ProviderConfig{
		ID: "e2e-xiaohuanxiong", Type: "xiaohuanxiong", Name: "小浣熊 E2E",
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
		fmt.Printf("  window %-8s label=%s percent=%.3f used=%.0f unit=%s\n",
			w.Key, w.Label, w.Percent, w.Used, w.Unit)
	}
	// Detail is best-effort: plan/expiry and today's consumption may be
	// absent without failing the query.
	if d := res.Detail; d != nil {
		fmt.Printf("  detail plan=%q expiresAt=%s expiresInSec=%d todayPoints=%.0f\n",
			d.GroupName, d.ExpiresAt, d.ExpiresInSec, d.TodayPoints)
	} else {
		fmt.Println("  detail: none (entitlement/bills unavailable)")
	}
}
