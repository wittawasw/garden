package garden

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

type codexUsageView struct {
	RedemptionNotice             string
	RedemptionNonce              string
	RuntimeID                    int64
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
	usage.Days, err = w.s.codexUsageDays()
	if err != nil {
		w.fail(rw, err)
		return
	}
	usage.PeakTokens = 1
	for _, day := range usage.Days {
		usage.PeakTokens = max(usage.PeakTokens, day.Tokens)
	}
	host, quota, outcome, err := w.s.runtimeCodexAccount(idValue(r.URL.Query().Get("host")), idValue(r.URL.Query().Get("runtime")))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		usage.QuotaNotice = "ChatGPT quota is available from an online host signed in to Codex."
	case err != nil:
		w.fail(rw, err)
		return
	default:
		usage.RuntimeID = host
		usage.Buckets = quota.buckets()
		usage.RedemptionNotice = codexResetNotices[outcome]
		if r.URL.Query().Get("redemption") == "pending" && outcome == "" {
			usage.RedemptionNotice = "Reset request queued on the host."
		}
		if bank := quota.RateLimitResetCredits; bank != nil {
			usage.BankedResets = bank.AvailableCount
			usage.BankedResetDetails = bank.Credits
			usage.BankedResetDetailsIncomplete = bank.AvailableCount != nil && len(bank.Credits) < *bank.AvailableCount
			var nonce [16]byte
			if _, err := rand.Read(nonce[:]); err != nil {
				w.fail(rw, err)
				return
			}
			usage.RedemptionNonce = hex.EncodeToString(nonce[:])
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
	host := idValue(r.PostForm.Get("host"))
	rid := idValue(r.PostForm.Get("runtime"))
	runtimeID, quota, _, err := w.s.runtimeCodexAccount(host, rid)
	if (host == 0 && rid == 0) || errors.Is(err, sql.ErrNoRows) {
		http.Error(rw, "The Codex host is unavailable", http.StatusConflict)
		return
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	if quota.RateLimitResetCredits == nil || !slices.ContainsFunc(quota.RateLimitResetCredits.Credits, func(credit codexBankedReset) bool {
		return credit.ID == creditID && (credit.ExpiresAt == 0 || credit.ExpiresAt > time.Now().Unix())
	}) {
		http.Error(rw, "The selected credit is unavailable", http.StatusConflict)
		return
	}
	key := hashToken("codex-reset:" + string(nonce) + creditID)
	_, err = w.s.db.Exec(`UPDATE host_codex_accounts SET credit_id=?,request_key=?,outcome=''
 WHERE runtime_id=? AND request_key<>? AND (request_key='' OR outcome<>'')`, creditID, key, runtimeID, key)
	if err != nil {
		w.fail(rw, err)
		return
	}
	destination := fmt.Sprintf("/agents/codex/usage?host=%d&redemption=pending", host)
	if rid != 0 {
		destination = fmt.Sprintf("/agents/codex/usage?runtime=%d&redemption=pending", rid)
	}
	http.Redirect(rw, r, destination, http.StatusSeeOther)
}

func (w *Web) releaseCodexQuota(rw http.ResponseWriter, r *http.Request, _ string) {
	if _, err := w.s.db.Exec("DELETE FROM codex_quota_holds WHERE runtime='codex' AND retry_at=0"); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/agents/codex/usage", http.StatusSeeOther)
}
