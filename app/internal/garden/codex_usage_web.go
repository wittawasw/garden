package garden

import (
	"database/sql"
	"errors"
	"net/http"
)

type codexUsageView struct {
	Days        []codexUsageDay
	PeakTokens  int64
	Buckets     []codexQuotaBucket
	QuotaNotice string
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
			}
		}
		if err != nil {
			usage.QuotaNotice = "ChatGPT quota is unavailable. Check Codex sign-in and CLI version."
		}
	}
	w.render(rw, 200, data)
}

func (w *Web) releaseCodexQuota(rw http.ResponseWriter, r *http.Request, _ string) {
	if _, err := w.s.db.Exec("DELETE FROM codex_quota_holds WHERE runtime='codex' AND retry_at=0"); err != nil {
		w.fail(rw, err)
		return
	}
	w.scheduler.notify()
	http.Redirect(rw, r, "/agents/codex/usage", http.StatusSeeOther)
}
