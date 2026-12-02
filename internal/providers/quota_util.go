package providers

import (
	"strconv"
	"strings"
	"time"
)

// normalizeBaseURL normalizes a user-provided panel address: trims spaces and
// trailing slashes, and prepends "https://" when no scheme was given. Returns
// "" for empty input so callers can report a missing address.
func normalizeBaseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimRight(raw, "/")
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	return raw
}

// valueAsFloat reads a JSON number or a numeric string ("100") from an any.
// JSON numbers unmarshal into float64.
func valueAsFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

// resetInSec converts a reset time value into seconds remaining from now.
// Accepts an ISO8601 string or a numeric epoch in seconds (<1e12) or
// milliseconds (>=1e12); zero/negative values mean "no reset time".
func resetInSec(v any, now time.Time) (int64, bool) {
	if v == nil {
		return 0, false
	}
	switch t := v.(type) {
	case string:
		ts, err := time.Parse(time.RFC3339, t)
		if err != nil {
			return 0, false
		}
		sec := int64(ts.Sub(now).Seconds())
		if sec < 0 {
			sec = 0
		}
		return sec, true
	case float64:
		if t <= 0 {
			return 0, false
		}
		ms := t
		if t < 1e12 {
			ms = t * 1000
		}
		sec := int64(ms/1000) - now.Unix()
		if sec < 0 {
			sec = 0
		}
		return sec, true
	}
	return 0, false
}

// windowFromLimitRemaining builds a WindowStatus from a (limit, remaining)
// quota pair, converting to used percent. limit <= 0 means the window is not
// applicable and is skipped. When no reset time is available the window is
// marked with ResetInSec = -1 so the UI hides the countdown instead of
// claiming the quota resets soon (e.g. quotas that only reset manually).
func windowFromLimitRemaining(limitV, remainV, resetV any, key, label string, now time.Time) (WindowStatus, bool) {
	limit, ok := valueAsFloat(limitV)
	if !ok || limit <= 0 {
		return WindowStatus{}, false
	}
	remaining, ok := valueAsFloat(remainV)
	if !ok {
		remaining = 0
	}
	used := limit - remaining
	if used < 0 {
		used = 0
	}
	percent := used / limit * 100
	if percent > 100 {
		percent = 100
	}
	w := WindowStatus{
		Key: key, Label: label, Percent: percent, Used: used, Total: limit,
		Status: "ok", ResetInSec: -1,
	}
	if sec, ok := resetInSec(resetV, now); ok {
		w.ResetInSec = sec
	}
	return w, true
}

// balanceWindow builds a single "余额" quota window from a remaining prepaid
// balance (DeepSeek / OpenRouter style accounts). Percent maps the balance
// against a 100-unit reference: >=100 remaining is 0% consumed (full), 0 is
// 100% consumed (depleted), linear in between. Total stays 0 (no real quota
// limit) and the currency is carried in Unit for the UI tooltip.
func balanceWindow(remaining float64, unit, label string) WindowStatus {
	return balanceWindowRef(remaining, unit, label, 100)
}

// balanceWindowRef is balanceWindow with an explicit reference scale: ref
// units remaining reads as full (0% consumed), 0 as depleted (100%).
// Point-based products use a larger ref than currencies — e.g. 小浣熊 maps
// against 10000 积分 (roughly its monthly quota scale).
func balanceWindowRef(remaining float64, unit, label string, ref float64) WindowStatus {
	pct := 100 - remaining/ref*100
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	return WindowStatus{
		Key: "balance", Label: label, Percent: pct, Used: remaining,
		Total: 0, ResetInSec: -1, Status: "ok", Unit: unit,
	}
}
