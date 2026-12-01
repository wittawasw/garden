package garden

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
)

type codexUsageView struct {
	RedemptionNotice             string
	RedemptionNonce              string
	BankedResetDetails           []codexBankedReset
	BankedResetDetailsIncomplete bool
	BankedResets                 *int
	Days                         []codexUsageDay
	PeakTokens                   int64
	Buckets                      []codexQuotaBucket
	QuotaNotice                  string
}

func (w *Web) codexUsagePage(rw http.ResponseWriter, r *http.Request, csrf string) {
	data, err := w.page("codex-usage", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	usage := &data.CodexUsage
	usage.RedemptionNotice = codexResetNotices[r.URL.Query().Get("redemption")]
	usage.Days, err = w.s.codexUsageDays()
	if err != nil {
		w.fail(rw, err)
		return
	}
	usage.PeakTokens = 1
	for _, day := range usage.Days {
		usage.PeakTokens = max(usage.PeakTokens, day.Tokens)
	}
	runtime, err := w.s.runtime("codex")
	switch {
	case errors.Is(err, sql.ErrNoRows):
		usage.QuotaNotice = "Register Codex with ChatGPT sign-in to view account quota."
	case err != nil:
		w.fail(rw, err)
		return
	case runtime.AuthMode != "chatgpt":
		usage.QuotaNotice = "API key quota is managed by the API provider."
	default:
		launch, err := w.s.launch(r.Context(), runtime, Project{}, "")
		if err == nil {
			defer launch.close()
			var quota codexQuotaResponse
			quota, err = readCodexQuota(r.Context(), launch)
			if err == nil {
				usage.Buckets = quota.buckets()
				if quota.RateLimitResetCredits != nil {
					bank := quota.RateLimitResetCredits
					usage.BankedResets = bank.AvailableCount
					usage.BankedResetDetails = bank.Credits
					usage.BankedResetDetailsIncomplete = bank.AvailableCount != nil && len(bank.Credits) < *bank.AvailableCount
					if len(bank.Credits) > 0 {
						var nonce [16]byte
						if _, err := rand.Read(nonce[:]); err != nil {
							w.fail(rw, err)
							return
						}
						usage.RedemptionNonce = hex.EncodeToString(nonce[:])
					}
				}
			}
		}
		if err != nil {
			usage.QuotaNotice = "ChatGPT quota is unavailable. Check Codex sign-in and CLI version."
		}
	}
	w.render(rw, 200, data)
}

var codexResetNotices = map[string]string{
	"reset":           "Banked reset redeemed.",
	"alreadyRedeemed": "This redemption was already completed.",
	"nothingToReset":  "No eligible quota window can be reset right now.",
	"noCredit":        "The selected banked reset is no longer available.",
	"failed":          "Codex did not confirm redemption. Check the refreshed balance before trying again.",
}

func (w *Web) redeemCodexReset(rw http.ResponseWriter, r *http.Request, _ string) {
	creditID := r.PostForm.Get("credit_id")
	nonce, err := hex.DecodeString(r.PostForm.Get("attempt"))
	if strings.TrimSpace(creditID) == "" || err != nil || len(nonce) != 16 {
		http.Error(rw, "Invalid reset selection", http.StatusBadRequest)
		return
	}
	runtime, err := w.s.runtime("codex")
	if errors.Is(err, sql.ErrNoRows) || (err == nil && runtime.AuthMode != "chatgpt") {
		http.Error(rw, "Sign in to Codex with ChatGPT to redeem a reset", http.StatusBadRequest)
		return
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var result struct{ Outcome string }
	launch, err := w.s.launch(ctx, runtime, Project{}, "")
	if err == nil {
		defer launch.close()
		var rpc *codexRPC
		rpc, err = openCodexRPC(ctx, launch)
		if err == nil {
			defer rpc.close()
			err = rpc.call("account/rateLimitResetCredit/consume", map[string]string{
				"creditId":       creditID,
				"idempotencyKey": hashToken("codex-reset:" + string(nonce) + creditID),
			}, &result)
		}
	}
	if err != nil || codexResetNotices[result.Outcome] == "" {
		result.Outcome = "failed"
	}
	http.Redirect(rw, r, "/agents/codex/usage?redemption="+result.Outcome, http.StatusSeeOther)
}

func (w *Web) releaseCodexQuota(rw http.ResponseWriter, r *http.Request, _ string) {
	if _, err := w.s.db.Exec("DELETE FROM codex_quota_holds WHERE runtime='codex' AND retry_at=0"); err != nil {
		w.fail(rw, err)
		return
	}
	w.scheduler.notify()
	http.Redirect(rw, r, "/agents/codex/usage", http.StatusSeeOther)
}
