package garden

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCodexQuotaPreflightAndResume(t *testing.T) {
	store, _ := testStore(t)
	repo := repository(t)
	id := insertIntent(t, store, repo, "Codex job", "codex", "true")
	quotaFile := filepath.Join(t.TempDir(), "quota")
	reset := time.Now().Add(time.Hour).Unix()
	writeQuota := func(used int) {
		t.Helper()
		body := fmt.Sprintf(`{"id":2,"result":{"rateLimits":{"primary":{"usedPercent":%d,"windowDurationMins":300,"resetsAt":%d},"secondary":{"usedPercent":69,"windowDurationMins":10080}}}}`, used, reset)
		if err := os.WriteFile(quotaFile, []byte(body+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeQuota(100)
	cli := fakeCLI(t, fmt.Sprintf(`
if [ "$1" = app-server ]; then
  while IFS= read -r line; do
    case "$line" in
      *'"method":"initialize"'*) echo '{"id":1,"result":{}}' ;;
      *'"method":"account/rateLimits/read"'*) cat %q ;;
    esac
  done
else
  echo '{"type":"thread.started","thread_id":"codex-fixture"}'
  echo '{"type":"turn.completed","usage":{"input_tokens":20,"output_tokens":5}}'
fi
`, quotaFile))
	runtime := agentRuntime{Kind: "codex", Binary: cli, AuthMode: "chatgpt", Config: "{}"}
	if err := store.saveRuntime(runtime); err != nil {
		t.Fatal(err)
	}
	profile := agentProfile{ID: 1, Runtime: "codex", Name: "Fixture", Model: "fixture"}
	if _, err := store.db.Exec("UPDATE intents SET agent_profile=? WHERE id=?", profileSnapshot(profile), id); err != nil {
		t.Fatal(err)
	}
	scheduler, err := NewScheduler(store, cli, "")
	if err != nil {
		t.Fatal(err)
	}
	execute := func(want string) {
		t.Helper()
		intent, project, attempt, err := store.claim()
		if err != nil {
			t.Fatal(err)
		}
		if err := scheduler.execute(context.Background(), intent, project, attempt); err != nil {
			t.Fatal(err)
		}
		saved, err := store.intent(id)
		if err != nil || saved.Status != want {
			t.Fatalf("intent = %+v, error = %v", saved, err)
		}
	}
	execute("queued")
	if _, err := os.Stat(store.workPath(id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected preflight to skip worktree creation, stat = %v", err)
	}
	if hold, err := store.codexQuotaHold(); err != nil || hold == nil || hold.RetryAt != reset {
		t.Fatalf("hold = %+v, error = %v", hold, err)
	}
	if _, _, _, err := store.claim(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("claim during quota hold = %v", err)
	}
	expireHold := func() {
		t.Helper()
		if _, err := store.db.Exec("UPDATE codex_quota_holds SET retry_at=?", time.Now().Unix()-1); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(quotaFile, []byte("{\"id\":2,\"error\":{\"code\":-32603}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	expireHold()
	execute("queued")
	if _, _, _, err := store.claim(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("claim after failed quota recheck = %v", err)
	}
	writeQuota(49)
	expireHold()
	execute("complete")
	saved, err := store.intent(id)
	if err != nil || saved.Attempts != 1 {
		t.Fatalf("intent = %+v, error = %v", saved, err)
	}
	web, err := NewWeb(store, scheduler, "garden", "local-password")
	if err != nil {
		t.Fatal(err)
	}
	mux, cookie, _ := loginTest(t, web)
	req := httptest.NewRequest("GET", "/agents/codex/usage", nil)
	req.AddCookie(cookie)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != 200 || !strings.Contains(res.Body.String(), `aria-label="5-hour window remaining" value="51"`) ||
		!strings.Contains(res.Body.String(), `aria-label="Weekly window remaining" value="31"`) ||
		!strings.Contains(res.Body.String(), "51% remaining") || !strings.Contains(res.Body.String(), "31% remaining") ||
		!strings.Contains(res.Body.String(), "25 tokens") || strings.Contains(res.Body.String(), "jobs are on hold") {
		t.Fatalf("usage page HTTP %d: %s", res.Code, res.Body.String())
	}
}

func TestCodexRunQuotaFailurePreservesSessionAndHoldsQueue(t *testing.T) {
	store, _ := testStore(t)
	repo := repository(t)
	id := insertIntent(t, store, repo, "Codex job", "codex", "false")
	cli := fakeCLI(t, `
echo saved > partial.txt
echo '{"type":"thread.started","thread_id":"saved-thread"}'
echo '{"type":"turn.failed","error":{"message":"You’ve hit your usage limit."}}'
exit 1
`)
	scheduler, err := NewScheduler(store, cli, "")
	if err != nil {
		t.Fatal(err)
	}
	i, p, a, err := store.claim()
	if err != nil {
		t.Fatal(err)
	}
	if err := scheduler.execute(context.Background(), i, p, a); err != nil {
		t.Fatal(err)
	}
	attempts, err := store.attempts(id)
	if err != nil || len(attempts) != 1 || attempts[0].Status != "quota" ||
		attempts[0].Session != "saved-thread" || !strings.Contains(attempts[0].Diff, "partial.txt") {
		t.Fatalf("attempts = %+v, error = %v", attempts, err)
	}
	other := insertIntent(t, store, repo, "OpenCode job", "opencode", "true")
	i, _, _, err = store.claim()
	if err != nil || i.ID != other {
		t.Fatalf("other runtime claim = %+v, error = %v", i, err)
	}
	web, err := NewWeb(store, scheduler, "garden", "local-password")
	if err != nil {
		t.Fatal(err)
	}
	mux, cookie, csrf := loginTest(t, web)
	fields := url.Values{"csrf": {csrf}}
	req := httptest.NewRequest("POST", "/agents/codex/usage/release", strings.NewReader(fields.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if hold, err := store.codexQuotaHold(); res.Code != 303 || hold != nil || err != nil {
		t.Fatalf("release HTTP %d, hold = %+v, error = %v", res.Code, hold, err)
	}
}
