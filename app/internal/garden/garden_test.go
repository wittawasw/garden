package garden

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

func testHost(t *testing.T, store *Store, binary string) (*hostClient, int64) {
	t.Helper()
	mux := http.NewServeMux()
	web := &Web{s: store}
	web.registerHosts(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	token, err := store.issuePairing()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err = EnrollHost(context.Background(), dir, server.URL, token); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var identity hostIdentity
	if err = json.Unmarshal(data, &identity); err != nil {
		t.Fatal(err)
	}
	host := &hostClient{dir: dir, server: identity.Server, key: identity.Key}
	if err = os.MkdirAll(host.home(), 0700); err != nil {
		t.Fatal(err)
	}
	wrapper := fakeCLI(t, fmt.Sprintf(`
case "$1" in
  --version) echo 2.0.0; exit ;;
  login) exit 0 ;;
  app-server)
    if [ "${GARDEN_TEST_QUOTA:-}" != "1" ]; then exit 1; fi ;;
esac
exec %q "$@"
`, binary))
	t.Setenv("GARDEN_CODEX", wrapper)
	t.Setenv("GARDEN_OPENCODE", wrapper)
	var id int64
	if err = store.db.QueryRow("SELECT id FROM hosts WHERE identity=?", hashToken(identity.Key)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// Keep execution on the real pairing, polling, checkout and result delivery paths.
	if _, err = store.db.Exec("INSERT INTO host_projects(host_id,project_id,repository) SELECT ?,id,path FROM projects", id); err != nil {
		t.Fatal(err)
	}
	if err = host.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"codex", "opencode"} {
		if err = store.toggleHostRuntime(id, kind); err != nil {
			t.Fatal(err)
		}
	}
	return host, id
}

func startTestHost(t *testing.T, store *Store, binary string) *hostClient {
	t.Helper()
	host, _ := testHost(t, store, binary)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if err := host.step(ctx); err != nil && ctx.Err() == nil {
				t.Error(err)
				return
			}
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return host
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
	startTestHost(t, store, binary)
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
	registeredPath := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(repo, registeredPath); err != nil {
		t.Fatal(err)
	}
	result := filepath.Join(repo, "result.txt")
	binaryResult := filepath.Join(repo, "verified.bin")
	if err := os.WriteFile(result, []byte("owner edit"), 0600); err != nil {
		t.Fatal(err)
	}
	id := insertIntent(t, store, registeredPath, "Build fixture", "codex", "test -f verified.bin")
	binary := fakeCLI(t, `
cat >/dev/null
printf verified > result.txt
printf '\000\377' > verified.bin
`)
	startTestHost(t, store, binary)
	if i := waitForIntent(t, store, id, "blocked"); !strings.Contains(i.Reason, "could not apply the verified changes") {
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
	web, err := NewWeb(store, "garden", "local-password")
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
	_, hostID := testHost(t, store, fakeCLI(t, "exit 0"))
	if _, err := store.db.Exec("INSERT INTO attempts(intent_id,started) VALUES (?,?)", first, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	store.Close()
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	i, err := reopened.intent(first)
	if err != nil || i.Status != "interrupted" {
		t.Fatalf("restart = %+v, %v", i, err)
	}
	if _, _, _, err = reopened.claimForHost(hostID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("interrupted queue released: %v", err)
	}

	web, err := NewWeb(reopened, "garden", "local-password")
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
	if next, _, _, err := reopened.claimForHost(hostID); err != nil || next.ID != second {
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
	startTestHost(t, store, binary)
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
	web, err := NewWeb(store, "garden", "local-password")
	if err != nil {
		t.Fatal(err)
	}
	mux, cookie, csrf := loginTest(t, web)
	providerForm := url.Values{"csrf": {csrf}, "name": {"Local Provider"}, "endpoint": {"https://provider.example/v1"}, "key": {"test-provider-secret"}}.Encode()
	providerEdit := url.Values{"csrf": {csrf}, "name": {"Renamed Provider"}, "endpoint": {"https://provider.example/v2"}}.Encode()
	skillForm := url.Values{"csrf": {csrf}, "action": {"save"}, "name": {"example"}, "manifest": {"---\nname: example\ndescription: Example skill.\n---\nExample."}}.Encode()
	runtimeForm := url.Values{
		"csrf": {csrf}, "name": {"Team Runtime"}, "executable": {"/tools/team-runtime"},
	}.Encode()
	codexForm := url.Values{
		"csrf": {csrf}, "binary": {fakeCLI(t, "exit 0")}, "auth_mode": {"api"},
	}.Encode()
	mcpForm := func(name, endpoint string) string {
		return url.Values{"csrf": {csrf}, "name": {name}, "endpoint": {endpoint}}.Encode()
	}
	var runtimeURL string
	for _, test := range []struct {
		method, path, body string
		signedIn           bool
		code               int
		contains           string
	}{
		{"GET", "/", "", false, 303, "/login"},
		{"GET", "/", "", true, 200, "Tracked intent"},
		{"GET", "/settings", "", true, 200, `aria-label="Settings"`},
		{"GET", "/settings/assistant", "", true, 200, `name="prompt"`},
		{"GET", "/settings/providers", "", true, 200, "New Provider"},
		{"GET", "/settings/providers/new", "", true, 200, "OpenAI-compatible base URL"},
		{"POST", "/assistant/provider", providerForm, true, 303, "/settings/providers/1"},
		{"GET", "/settings/providers/1", "", true, 200, "API key saved"},
		{"GET", "/settings/providers/1/edit", "", true, 200, "Leave blank to keep the saved API key."},
		{"POST", "/settings/providers/1", providerEdit, true, 303, "/settings/providers/1"},
		{"GET", "/settings/providers/1", "", true, 200, "Renamed Provider"},
		{"GET", "/settings/providers", "", true, 200, "https://provider.example/v2"},
		{"GET", "/settings/mcp", "", true, 200, "Internal MCP"},
		{"GET", "/settings/mcp", "", true, 200, "Refresh all MCP connections"},
		{"POST", "/settings/mcp", "action=refresh", true, 403, "Invalid form token"},
		{"GET", "/settings/mcp", "", true, 200, `href="/settings/mcp/new">Add MCP Connection</a>`},
		{"GET", "/settings/mcp/new", "", true, 200, `name="endpoint"`},
		{"POST", "/settings/mcp/new", "", true, 403, "Invalid form token"},
		{"POST", "/settings/mcp/new", mcpForm("drop", "http://drop.example/mcp"), true, 400, "Enter an HTTPS MCP endpoint"},
		{"POST", "/settings/mcp/new", mcpForm("drop", "https://drop.example/mcp"), true, 303, "/settings/mcp/connections/drop"},
		{"POST", "/settings/mcp/new", mcpForm("drop", "https://other.example/mcp"), true, 409, "already exists"},
		{"GET", "/settings/mcp/connections/drop", "", true, 200, "https://drop.example/mcp"},
		{"POST", "/settings/mcp/connections/drop", url.Values{"csrf": {csrf}, "action": {"disable"}, "token": {"bad token"}}.Encode(), true, 400, "Enter a valid bearer token."},
		{"POST", "/settings/mcp/connections/drop", url.Values{"csrf": {csrf}, "action": {"disable"}, "token": {"mcp-test-secret"}}.Encode(), true, 303, "/settings/mcp/connections/drop"},
		{"GET", "/settings/mcp/connections/drop", "", true, 200, "Disabled"},
		{"GET", "/settings/mcp/connections/drop/edit", "", true, 200, "Leave blank to keep the existing token."},
		{"POST", "/settings/mcp/connections/drop", url.Values{"csrf": {csrf}, "action": {"enable"}}.Encode(), true, 303, "/settings/mcp/connections/drop"},
		{"GET", "/settings/mcp/connections/drop", "", true, 200, "Enabled"},
		{"GET", "/settings/mcp/connections/drop/edit", "", true, 200, "Leave blank to keep the existing token."},
		{"GET", "/settings/mcp", "", true, 200, "https://drop.example/mcp"},
		{"GET", "/settings/mcp/connections/drop", "", true, 200, "Refresh tools"},
		{"POST", "/settings/mcp/connections/drop", url.Values{"csrf": {csrf}, "action": {"refresh"}}.Encode(), true, 303, "/settings/mcp/connections/drop"},
		{"POST", "/settings/mcp", url.Values{"csrf": {csrf}, "action": {"refresh"}}.Encode(), true, 303, "/settings/mcp?refreshed=1"},
		{"GET", "/settings/mcp/connections/drop", "", true, 200, "Could not reach the MCP endpoint."},
		{"GET", "/settings/mcp/internal", "", true, 200, "list_projects"},
		{"GET", "/settings/mcp/internal/edit", "", true, 200, `name="action"`},
		{"GET", "/skills", "", true, 200, "No skills yet."},
		{"GET", "/skills/library/new", "", true, 200, `<title>New Skill · Garden</title>`},
		{"POST", "/skills", skillForm, true, 303, "/skills/example"},
		{"GET", "/skills/example", "", true, 200, "SKILL.md"},
		{"GET", "/skills/example/edit", "", true, 200, `name="manifest"`},
		{"GET", "/agents", "", true, 200, `id="resource-title">Agents</h1>`},
		{"GET", "/ai-agents", "", true, 200, `href="/agents/new">New Agent</a>`},
		{"GET", "/agents/new", "", false, 303, "/login"},
		{"GET", "/agents/new", "", true, 200, "Register a runtime to create an agent."},
		{"GET", "/agents/runtime", "", false, 303, "/login"},
		{"GET", "/agents/runtime", "", true, 200, "No runtimes yet."},
		{"GET", "/runtimes", "", true, 200, "No runtimes yet."},
		{"GET", "/runtimes/new", "", true, 200, `<select name="kind" required>`},
		{"GET", "/runtimes/new?kind=codex", "", true, 303, "/agents/runtimes/codex"},
		{"GET", "/runtimes/new?kind=opencode", "", true, 303, "/agents/runtimes/opencode"},
		{"GET", "/runtimes/new?kind=unknown", "", true, 400, "Choose a runtime type."},
		{"GET", "/runtimes/codex", "", true, 200, "Setup needed"},
		{"GET", "/agents/runtimes/codex", "", true, 200, `name="auth_mode"`},
		{"POST", "/runtimes", "", true, 403, "Invalid form token"},
		{"POST", "/runtimes", runtimeForm, true, 303, "/runtimes"},
		{"GET", "/runtimes", "", true, 200, `href="/runtimes/custom/{id}">Team Runtime</a>`},
		{"GET", "/runtimes/custom/{id}", "", true, 200, "/tools/team-runtime"},
		{"GET", "/runtimes/custom/{id}/edit", "", true, 200, "Edit Runtime"},
		{"POST", "/runtimes/custom/{id}", runtimeForm, true, 303, "/runtimes/custom/{id}"},
		{"POST", "/agents/runtimes/codex", codexForm, true, 303, "/agents/runtimes/codex?saved=runtime"},
		{"GET", "/runtimes", "", true, 200, "Codex CLI"},
		{"GET", "/runtimes/new", "", true, 200, `<option value="opencode">OpenCode CLI</option>`},
		{"GET", "/runtimes/new?kind=codex", "", true, 303, "/runtimes/codex"},
		{"GET", "/projects/new", "", true, 200, "Choose folder"},
		{"POST", "/projects/choose-directory", "", false, 303, "/login"},
		{"POST", "/projects/choose-directory", "", true, 403, "Invalid form token"},
		{"GET", "/intents/1", "", true, 200, "Latest run output"},
		{"GET", "/intents/new", "", true, 200, "OpenCode CLI"},
		{"POST", "/intents/1/control", "action=cancel", true, 403, "Invalid form token"},
	} {
		test.path = strings.Replace(test.path, "/runtimes/custom/{id}", runtimeURL, 1)
		test.contains = strings.Replace(test.contains, "/runtimes/custom/{id}", runtimeURL, 1)
		r := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if test.signedIn {
			r.AddCookie(cookie)
		}
		result := httptest.NewRecorder()
		mux.ServeHTTP(result, r)
		if test.method == "POST" && test.path == "/runtimes" && result.Code == http.StatusSeeOther {
			var id string
			if err := store.db.QueryRow("SELECT id FROM runtimes WHERE name='Team Runtime'").Scan(&id); err != nil {
				t.Fatal(err)
			}
			if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) {
				t.Fatalf("expected UUIDv7 runtime ID, got %q", id)
			}
			runtimeURL = customRuntimeURL(id)
		}
		content := result.Body.String()
		if test.code == http.StatusSeeOther {
			content = result.Header().Get("Location")
		}
		if test.path == "/settings" && (strings.Contains(content, `aria-label="Projects"`) || !strings.Contains(content, "<h1>General</h1>")) {
			t.Fatal("incorrect General settings layout")
		}
		if test.path == "/runtimes" && test.contains == "No runtimes yet." &&
			(strings.Contains(content, "Codex CLI") || strings.Contains(content, "OpenCode CLI") || strings.Contains(content, "Codex Usage")) {
			t.Fatal("the empty runtimes page advertised an unconfigured runtime")
		}
		if test.path == "/runtimes" && test.contains == "Codex CLI" &&
			(strings.Contains(content, "OpenCode CLI") || !strings.Contains(content, "Codex Usage")) {
			t.Fatal("the runtimes page should show Codex and its usage after setup")
		}
		if test.path == "/runtimes/new" {
			hasCodex := strings.Contains(content, `<option value="codex">Codex CLI</option>`)
			if hasCodex != (test.contains == `<select name="kind" required>`) ||
				!strings.Contains(content, `<option value="opencode">OpenCode CLI</option>`) {
				t.Fatal("the New Runtime dropdown should contain the unconfigured runtime types")
			}
		}
		if test.method == "GET" && test.signedIn {
			markupContent := strings.Join(strings.Fields(content), " ")
			var activeResource string
			switch test.path {
			case "/settings/providers", "/settings/providers/new", "/settings/providers/1", "/settings/providers/1/edit":
				activeResource = "/settings/providers"
			case "/settings/mcp", "/settings/mcp/internal", "/settings/mcp/internal/edit":
				activeResource = "/settings/mcp"
			case "/skills", "/skills/library/new", "/skills/example", "/skills/example/edit":
				activeResource = "/skills"
			case "/agents", "/ai-agents", "/agents/new":
				activeResource = "/agents"
			case "/runtimes", "/runtimes/new", "/agents/runtime", "/runtimes/codex", "/agents/runtimes/codex", runtimeURL, runtimeURL + "/edit":
				activeResource = "/runtimes"
			}
			if activeResource != "" && !strings.Contains(markupContent, `href="`+activeResource+`" class="nav-link selected" aria-current="page"`) {
				t.Fatalf("wrong Resources menu selection on %s", test.path)
			}

			markupContent = strings.ReplaceAll(markupContent, "> <", "><")
			var view, markup string
			switch test.path {
			case "/agents", "/runtimes", "/settings/providers", "/skills", "/settings/mcp":
				view, markup = "list", `<th scope="col">Name</th><th scope="col">Details</th><th scope="col">Status</th>`
			case "/runtimes/codex", runtimeURL, "/settings/providers/1", "/skills/example", "/settings/mcp/internal":
				view, markup = "details", `<dl class="resource-facts">`
			case "/runtimes/new", "/agents/runtimes/codex", "/settings/providers/new", "/skills/library/new":
				view, markup = "new", `class="form resource-form"`
			case runtimeURL + "/edit", "/settings/providers/1/edit", "/skills/example/edit", "/settings/mcp/internal/edit":
				view, markup = "edit", `class="form resource-form"`
			}
			if view != "" && (!strings.Contains(markupContent, `data-resource-view="`+view+`"`) || !strings.Contains(markupContent, markup)) {
				t.Fatalf("wrong shared resource layout on %s", test.path)
			}
			if strings.Contains(content, "mcp-test-secret") || strings.Contains(content, "test-provider-secret") || strings.Contains(content, "provider-key-") {
				t.Fatalf("provider key exposed on %s", test.path)
			}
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
	host := startTestHost(t, store, binary)
	file := filepath.Join(host.attemptDir(1), "checkout", "partial.txt")
	var err error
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
	web, err := NewWeb(store, "garden", "local-password")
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
