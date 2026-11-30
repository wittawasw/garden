package garden

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func repository(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=Garden Tests", "-c", "user.email=garden@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Initial commit"},
	} {
		if output, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	return dir
}

func testStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	migrate := exec.Command("make", "migrate", "GARDEN_DATA_DIR="+dir)
	migrate.Dir = "../../.."
	if output, err := migrate.CombinedOutput(); err != nil {
		t.Fatalf("migrate test database: %v: %s", err, output)
	}
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store, dir
}

func insertIntent(t *testing.T, s *Store, repo, title, agent, check string) int64 {
	t.Helper()
	if _, err := s.db.Exec("INSERT OR IGNORE INTO projects(name,path) VALUES ('Test project',?)", repo); err != nil {
		t.Fatal(err)
	}
	r, err := s.db.Exec(`INSERT INTO intents(project_id,title,goal,check_cmd,agent,budget,status,due)
 SELECT id,?,'Build a test fixture',?,?,4,'queued',? FROM projects WHERE path=?`, title, check, agent, time.Now().Unix(), repo)
	if err != nil {
		t.Fatal(err)
	}
	id, err := r.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func fakeCLI(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitForIntent(t *testing.T, s *Store, id int64, status string) Intent {
	t.Helper()
	end := time.Now().Add(12 * time.Second)
	for time.Now().Before(end) {
		i, err := s.intent(id)
		if err != nil {
			t.Fatal(err)
		}
		if i.Status == status {
			return i
		}
		time.Sleep(35 * time.Millisecond)
	}
	i, _ := s.intent(id)
	t.Fatalf("intent %d = %s (%s), want %s", id, i.Status, i.Reason, status)
	return Intent{}
}

func startScheduler(t *testing.T, s *Scheduler) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func TestSchedulerContinuesUntilIndependentCheckPasses(t *testing.T) {
	store, _ := testStore(t)
	repo := repository(t)
	id := insertIntent(t, store, repo, "Build fixture", "codex", `[ "$(cat result.txt)" = passed ]`)
	binary := fakeCLI(t, `
case " $* " in
 *" resume "*)
  case " $* " in *" test-session "*) ;; *) exit 70 ;; esac
  grep -q "Latest acceptance output" > /dev/null
  printf '%s\n' passed > result.txt
  ;;
 *)
  cat > /dev/null
  echo partial > result.txt
  ;;
esac
printf '%s\n' '{"type":"thread.started","thread_id":"test-session"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"Checkpoint saved"}}'
`)
	scheduler, err := NewScheduler(store, binary, binary)
	if err != nil {
		t.Fatal(err)
	}
	startScheduler(t, scheduler)
	i := waitForIntent(t, store, id, "complete")
	if i.Attempts != 2 || i.Checkpoint != "Checkpoint saved" {
		t.Fatalf("unexpected intent: %+v", i)
	}
	history, err := store.attempts(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[1].Status != "retry" || history[0].Status != "complete" || history[0].Session != "test-session" ||
		history[0].Head == "" || history[0].Tree == "" || !strings.Contains(history[0].Diff, "+passed") {
		t.Fatalf("unexpected attempt history: %+v", history)
	}
	result, err := os.ReadFile(filepath.Join(repo, "result.txt"))
	if err != nil || string(result) != "passed\n" {
		t.Fatalf("expected verified result in the project checkout, got %q: %v", result, err)
	}
	if err = exec.Command("git", "-C", repo, "cat-file", "-e", "refs/garden/snapshots/"+history[0].Tree).Run(); err != nil {
		t.Fatalf("verified snapshot was not retained: %v", err)
	}
}

func TestIntegrationConflictPreservesCheckoutAndCanBeRetried(t *testing.T) {
	store, _ := testStore(t)
	repo := repository(t)
	result := filepath.Join(repo, "result.txt")
	binaryResult := filepath.Join(repo, "verified.bin")
	if err := os.WriteFile(result, []byte("owner edit"), 0600); err != nil {
		t.Fatal(err)
	}
	id := insertIntent(t, store, repo, "Build fixture", "codex", "test -f verified.bin")
	binary := fakeCLI(t, `
cat >/dev/null
printf verified > result.txt
printf '\000\377' > verified.bin
`)
	scheduler, err := NewScheduler(store, binary, binary)
	if err != nil {
		t.Fatal(err)
	}
	startScheduler(t, scheduler)
	if i := waitForIntent(t, store, id, "blocked"); !strings.Contains(i.Reason, "Integration is blocked") {
		t.Fatalf("unexpected blocker: %s", i.Reason)
	}
	if data, err := os.ReadFile(result); err != nil || string(data) != "owner edit" {
		t.Fatalf("project edit changed: %q, %v", data, err)
	}
	if _, err := os.Stat(binaryResult); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("patch was partially applied: %v", err)
	}
	if err := os.Remove(result); err != nil {
		t.Fatal(err)
	}
	web, err := NewWeb(store, scheduler, "garden", "local-password")
	if err != nil {
		t.Fatal(err)
	}
	mux, cookie, csrf := loginTest(t, web)
	form := url.Values{"csrf": {csrf}, "action": {"integrate"}}.Encode()
	req := httptest.NewRequest("POST", fmt.Sprintf("/intents/%d/control", id), strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, req)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("retry response: %d %s", response.Code, response.Body.String())
	}
	if i := waitForIntent(t, store, id, "complete"); i.Attempts != 1 {
		t.Fatalf("integration retried the agent: %+v", i)
	}
	if data, err := os.ReadFile(binaryResult); err != nil || string(data) != "\x00\xff" {
		t.Fatalf("binary result: %q, %v", data, err)
	}
	if staged, err := exec.Command("git", "-C", repo, "diff", "--cached", "--name-only").Output(); err != nil || len(staged) != 0 {
		t.Fatalf("integration modified the index: %q, %v", staged, err)
	}
}

func TestRestartHoldsQueueUntilInterruptedAttemptIsReconciled(t *testing.T) {
	store, dir := testStore(t)
	repo := repository(t)
	first := insertIntent(t, store, repo, "Work in progress", "opencode", "true")
	second := insertIntent(t, store, repo, "Next in queue", "opencode", "true")
	if _, err := Open(dir); err == nil {
		t.Fatal("second instance acquired the same data directory")
	}
	if i, _, _, err := store.claim(); err != nil || i.ID != first {
		t.Fatalf("claim = %d, %v", i.ID, err)
	}
	store.Close()
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	scheduler, err := NewScheduler(reopened, "", "")
	if err != nil {
		t.Fatal(err)
	}
	i, err := reopened.intent(first)
	if err != nil || i.Status != "interrupted" {
		t.Fatalf("restart = %+v, %v", i, err)
	}
	if _, _, _, err = reopened.claim(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("interrupted queue released: %v", err)
	}

	web, err := NewWeb(reopened, scheduler, "garden", "local-password")
	if err != nil {
		t.Fatal(err)
	}
	mux, cookie, csrf := loginTest(t, web)
	r := httptest.NewRequest("POST", "/intents/1/control", strings.NewReader(url.Values{
		"csrf": {csrf}, "action": {"recover"}, "confirmed": {"yes"},
	}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(cookie)
	result := httptest.NewRecorder()
	mux.ServeHTTP(result, r)
	if result.Code != 303 {
		t.Fatalf("recover HTTP status %d: %s", result.Code, result.Body.String())
	}
	if next, _, _, err := reopened.claim(); err != nil || next.ID != second {
		t.Fatalf("next claim = %d, %v", next.ID, err)
	}
}

func TestOpenCodeStallAndVerifiedStateMutation(t *testing.T) {
	store, _ := testStore(t)
	repo := repository(t)
	stalled := insertIntent(t, store, repo, "Stalled", "opencode", "false")
	mutated := insertIntent(t, store, repo, "Mutated", "opencode", "touch unexpected.txt")
	binary := fakeCLI(t, `
case " $* " in *" --standalone --format json "*) ;; *) exit 71 ;; esac
printf '%s\n' '{"type":"text","sessionID":"open-session","part":{"text":"Checkpoint from OpenCode"}}'
`)
	scheduler, err := NewScheduler(store, binary, binary)
	if err != nil {
		t.Fatal(err)
	}
	startScheduler(t, scheduler)
	if i := waitForIntent(t, store, stalled, "blocked"); i.Attempts != 1 || !strings.Contains(i.Reason, "no Git changes") {
		t.Fatalf("unexpected stall: %+v", i)
	}
	if i := waitForIntent(t, store, mutated, "blocked"); i.Attempts != 1 || !strings.Contains(i.Reason, "changed the Git state") {
		t.Fatalf("unexpected mutation: %+v", i)
	}
}

func loginTest(t *testing.T, web *Web) (*http.ServeMux, *http.Cookie, string) {
	t.Helper()
	mux := http.NewServeMux()
	web.Register(mux)
	r := httptest.NewRequest("POST", "/login", strings.NewReader("username=garden&password=local-password"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	result := httptest.NewRecorder()
	mux.ServeHTTP(result, r)
	cookies := result.Result().Cookies()
	if result.Code != 303 || len(cookies) != 1 || !cookies[0].HttpOnly {
		t.Fatalf("sign in HTTP status %d: %s", result.Code, result.Body.String())
	}
	return mux, cookies[0], hashToken("garden-form:" + cookies[0].Value)
}

func TestDashboardRendersAndRejectsUnauthenticatedOrForgedActions(t *testing.T) {
	store, _ := testStore(t)
	id := insertIntent(t, store, repository(t), "Tracked intent", "codex", "true")
	if id != 1 {
		t.Fatal("unexpected fixture ID")
	}
	scheduler, err := NewScheduler(store, "", "")
	if err != nil {
		t.Fatal(err)
	}
	web, err := NewWeb(store, scheduler, "garden", "local-password")
	if err != nil {
		t.Fatal(err)
	}
	mux, cookie, csrf := loginTest(t, web)
	runtimeForm := url.Values{
		"csrf": {csrf}, "name": {"Team Runtime"}, "executable": {"/tools/team-runtime"},
	}.Encode()
	for _, test := range []struct {
		method, path, body string
		signedIn           bool
		code               int
		contains           string
	}{
		{"GET", "/", "", false, 303, "/login"},
		{"GET", "/", "", true, 200, "Tracked intent"},
		{"GET", "/agents", "", true, 200, "Go to Runtimes"},
		{"GET", "/ai-agents", "", true, 200, `href="/agents/new">New Agent</a>`},
		{"GET", "/agents/new", "", false, 303, "/login"},
		{"GET", "/agents/new", "", true, 200, "Register a runtime to create an agent."},
		{"GET", "/agents/runtime", "", false, 303, "/login"},
		{"GET", "/agents/runtime", "", true, 200, "<h2>Codex Usage</h2>"},
		{"GET", "/runtimes", "", true, 200, "Codex CLI"},
		{"GET", "/runtimes/new", "", true, 200, "Add Runtime"},
		{"POST", "/runtimes", "", true, 403, "Invalid form token"},
		{"POST", "/runtimes", runtimeForm, true, 303, "/runtimes"},
		{"GET", "/runtimes", "", true, 200, "Team Runtime"},
		{"GET", "/projects/new", "", true, 200, "Choose folder"},
		{"POST", "/projects/choose-directory", "", false, 303, "/login"},
		{"POST", "/projects/choose-directory", "", true, 403, "Invalid form token"},
		{"GET", "/intents/1", "", true, 200, "Latest run output"},
		{"GET", "/intents/new", "", true, 200, "OpenCode CLI"},
		{"POST", "/intents/1/control", "action=cancel", true, 403, "Invalid form token"},
	} {
		r := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if test.signedIn {
			r.AddCookie(cookie)
		}
		result := httptest.NewRecorder()
		mux.ServeHTTP(result, r)
		content := result.Body.String()
		if test.code == http.StatusSeeOther {
			content = result.Header().Get("Location")
		}
		if strings.Contains(content, `href="/agents/codex/usage" class="nav-link`) ||
			((test.path == "/agents" || test.path == "/ai-agents") && strings.Contains(content, "Codex CLI")) {
			t.Fatalf("unexpected sidebar link or runtime list on %s", test.path)
		}
		if result.Code != test.code || !strings.Contains(content, test.contains) {
			t.Fatalf("%s %s: HTTP %d, expected %d and %q: %s", test.method, test.path, result.Code, test.code, test.contains, result.Body.String())
		}
	}
}

func TestPauseStopsCLIAndPreservesPartialWork(t *testing.T) {
	store, _ := testStore(t)
	repo := repository(t)
	id := insertIntent(t, store, repo, "Pause while editing", "codex", "true")
	binary := fakeCLI(t, `
printf '%s\n' '{"type":"thread.started","thread_id":"pause-session"}'
cat > /dev/null
echo partial > partial.txt
exec sleep 30
`)
	scheduler, err := NewScheduler(store, binary, binary)
	if err != nil {
		t.Fatal(err)
	}
	startScheduler(t, scheduler)
	file := filepath.Join(store.workPath(id), "partial.txt")
	ready := time.Now().Add(8 * time.Second)
	for {
		if _, err = os.Stat(file); err == nil {
			break
		}
		if time.Now().After(ready) {
			t.Fatalf("agent did not create partial work: %v", err)
		}
		time.Sleep(35 * time.Millisecond)
	}
	web, err := NewWeb(store, scheduler, "garden", "local-password")
	if err != nil {
		t.Fatal(err)
	}
	mux, cookie, csrf := loginTest(t, web)
	r := httptest.NewRequest("POST", "/intents/1/control", strings.NewReader(url.Values{
		"csrf": {csrf}, "action": {"pause"},
	}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(cookie)
	result := httptest.NewRecorder()
	mux.ServeHTTP(result, r)
	if result.Code != 303 {
		t.Fatalf("pause HTTP status %d: %s", result.Code, result.Body.String())
	}
	waitForIntent(t, store, id, "paused")
	history, err := store.attempts(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].Status != "paused" || history[0].Session != "pause-session" ||
		processAlive(history[0].PGID) || !strings.Contains(history[0].Diff, "+partial") {
		t.Fatalf("pause did not preserve partial work and stop the CLI: %+v", history)
	}
}
