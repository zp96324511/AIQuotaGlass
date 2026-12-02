//go:build opencodee2e

package providers

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"aiquotaglass/internal/config"
)

// Real-account end-to-end test against the OpenCode console API. Run
// explicitly with:
//
//	OPENCODE_COOKIE='st_...' OPENCODE_WORKSPACE='wrk_...' \
//	  go test ./internal/providers/ -tags opencodee2e -run TestOpenCodeGoE2E -v
//
// Credentials come from env so they never land in the repo.
func TestOpenCodeGoE2E(t *testing.T) {
	cookie := os.Getenv("OPENCODE_COOKIE")
	if cookie == "" {
		t.Skip("OPENCODE_COOKIE not set")
	}
	cfg := config.ProviderConfig{
		ID: "e2e-opencode", Type: "opencode-go", Name: "OpenCode Go E2E",
		Workspace: os.Getenv("OPENCODE_WORKSPACE"), Cookie: cookie,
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
		fmt.Printf("  window %-8s label=%-6s percent=%.3f reset=%ds status=%s\n",
			w.Key, w.Label, w.Percent, w.ResetInSec, w.Status)
	}
	if d := res.Detail; d != nil {
		fmt.Printf("  detail requests=%d cost=$%.4f cacheHit=%.1f%%\n", d.Requests, d.Cost, d.CacheHit)
	} else {
		t.Fatal("detail missing")
	}
}
