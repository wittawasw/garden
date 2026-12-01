package garden

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

type codexTokens struct {
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
}

type codexHold struct {
	RetryAt int64
	Model   string
}

const codexQuotaRecheck = 5 * time.Minute

type codexQuotaWindow struct {
	UsedPercent        *int
	WindowDurationMins int
	ResetsAt           int64
}

func (w codexQuotaWindow) RemainingPercent() int {
	return 100 - min(100, max(0, *w.UsedPercent))
}

func (w codexQuotaWindow) Duration() string {
	switch {
	case w.WindowDurationMins == 0:
		return "Usage window"
	case w.WindowDurationMins == 7*1440:
		return "Weekly window"
	case w.WindowDurationMins%1440 == 0:
		return fmt.Sprintf("%d-day window", w.WindowDurationMins/1440)
	case w.WindowDurationMins%60 == 0:
		return fmt.Sprintf("%d-hour window", w.WindowDurationMins/60)
	default:
		return fmt.Sprintf("%d-minute window", w.WindowDurationMins)
	}
}

type codexQuotaBucket struct {
	LimitID, LimitName, NormalModelSlug, RateLimitReachedType string
	Primary, Secondary                                        *codexQuotaWindow
	SpendControlReached                                       bool
	IndividualLimit                                           *struct{ ResetsAt int64 }
}

func (b codexQuotaBucket) hasData() bool {
	return (b.Primary != nil && b.Primary.UsedPercent != nil) ||
		(b.Secondary != nil && b.Secondary.UsedPercent != nil) || b.RateLimitReachedType != "" || b.SpendControlReached
}

func (b codexQuotaBucket) Label() string {
	if b.LimitName != "" {
		return b.LimitName
	}
	if b.LimitID == "codex" || b.LimitID == "" {
		return "Codex"
	}
	return b.LimitID
}

func (b codexQuotaBucket) Windows() []*codexQuotaWindow {
	var windows []*codexQuotaWindow
	for _, w := range []*codexQuotaWindow{b.Primary, b.Secondary} {
		if w != nil && w.UsedPercent != nil {
			windows = append(windows, w)
		}
	}
	return windows
}

type codexBankedReset struct {
	ID        string
	Title     string
	ExpiresAt int64
}

type codexQuotaResponse struct {
	RateLimits            codexQuotaBucket
	RateLimitsByLimitID   map[string]codexQuotaBucket
	RateLimitResetCredits *struct {
		AvailableCount *int
		Credits        []codexBankedReset
	}
}

func (q codexQuotaResponse) buckets() []codexQuotaBucket {
	byID := q.RateLimitsByLimitID
	list := make([]codexQuotaBucket, 0, len(byID)+1)
	main := q.RateLimits.LimitID
	if main == "" {
		main = "codex"
	}
	if !byID[main].hasData() && q.RateLimits.hasData() {
		list = append(list, q.RateLimits)
	}
	for id, bucket := range byID {
		if !bucket.hasData() {
			continue
		}
		if bucket.LimitID == "" {
			bucket.LimitID = id
		}
		list = append(list, bucket)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].LimitID < list[j].LimitID })
	return list
}

func (q codexQuotaResponse) hold(now time.Time, model string) (*codexHold, bool) {
	var result *codexHold
	var observed bool
	for _, bucket := range q.buckets() {
		if bucket.LimitID != "" && bucket.LimitID != "codex" &&
			(bucket.NormalModelSlug == "" || bucket.NormalModelSlug != model) {
			continue
		}
		observed = true
		retry := int64(0)
		switch bucket.RateLimitReachedType {
		case "", "rate_limit_reached":
		default:
			return &codexHold{}, true
		}
		if bucket.SpendControlReached {
			if bucket.IndividualLimit == nil || bucket.IndividualLimit.ResetsAt <= now.Unix() {
				return &codexHold{}, true
			}
			retry = bucket.IndividualLimit.ResetsAt
		}
		for _, window := range bucket.Windows() {
			if *window.UsedPercent >= 100 {
				reset := window.ResetsAt
				if reset <= now.Unix() {
					reset = now.Add(codexQuotaRecheck).Unix()
				}
				retry = max(retry, reset)
			}
		}
		if retry == 0 && bucket.RateLimitReachedType == "rate_limit_reached" {
			retry = now.Add(codexQuotaRecheck).Unix()
		}
		if retry > 0 {
			if result == nil {
				result = &codexHold{}
			}
			result.RetryAt = max(result.RetryAt, retry)
		}
	}
	return result, observed
}

func readCodexQuota(parent context.Context, launch runtimeLaunch) (codexQuotaResponse, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	var quota codexQuotaResponse
	rpc, err := openCodexRPC(ctx, launch)
	if err != nil {
		return quota, err
	}
	defer rpc.close()
	if err := rpc.call("account/rateLimits/read", nil, &quota); err != nil {
		return quota, err
	}
	if len(quota.buckets()) == 0 && (quota.RateLimitResetCredits == nil || quota.RateLimitResetCredits.AvailableCount == nil) {
		return quota, errors.New("Codex returned no quota data")
	}
	return quota, nil
}

func (s *Store) codexQuotaHold() (*codexHold, error) {
	var hold codexHold
	err := s.db.QueryRow("SELECT retry_at,model FROM codex_quota_holds WHERE runtime='codex'").Scan(&hold.RetryAt, &hold.Model)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &hold, err
}

type codexUsageDay struct {
	Date   string
	Tokens int64
}

func (s *Store) codexUsageDays() ([]codexUsageDay, error) {
	rows, err := s.db.Query(`SELECT date(a.finished,'unixepoch'), sum(a.codex_input_tokens + a.codex_output_tokens)
 FROM attempts a JOIN intents i ON i.id=a.intent_id
 WHERE i.agent='codex' AND a.codex_input_tokens IS NOT NULL
 AND a.finished>=unixepoch('now','start of day','-29 days')
 GROUP BY 1 ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var days []codexUsageDay
	for rows.Next() {
		var day codexUsageDay
		if err := rows.Scan(&day.Date, &day.Tokens); err != nil {
			return nil, err
		}
		days = append(days, day)
	}
	return days, rows.Err()
}

func codexQuotaError(message string) bool {
	message = strings.ToLower(message)
	for _, marker := range []string{
		"hit your usage limit", "usage limit reached", "usage limit has been reached", "usage limit exceeded",
		"usage_limit_reached", "usagelimitexceeded", "exceeded your current quota", "quota exceeded",
		"quota_exceeded", "insufficient_quota", "billing_hard_limit_reached",
		"out of credits", "spend cap", "spend limit exceeded", "spendlimitexceeded",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}
