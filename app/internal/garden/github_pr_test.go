package garden

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPullRequestWorkflow(t *testing.T) {
	var s *Store
	if dir := os.Getenv("GARDEN_PR_TEST_DATA"); dir != "" {
		data, err := os.ReadFile(filepath.Join(dir, "garden.db"))
		if err != nil {
			t.Fatal(err)
		}
		copyDir := t.TempDir()
		if err = os.WriteFile(filepath.Join(copyDir, "garden.db"), data, 0600); err != nil {
			t.Fatal(err)
		}
		s, err = Open(copyDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
	} else {
		s, _ = testStore(t)
		intent := insertIntent(t, s, repository(t), "Verify GitHub attempt branch publication", "codex", "true")
		statements := []string{
			"INSERT INTO hosts(id,name,platform,identity) VALUES(1,'Host','test','test')",
			fmt.Sprintf("INSERT INTO attempts(id,intent_id,started,status,diff) VALUES(5,%d,0,'complete','test patch')", intent),
			"INSERT INTO host_git_tasks(host_id,project_id,attempt_id,operation,repo,target,state,branch) VALUES(1,1,5,'push','wittawasw/garden','main','published','garden/intent-5/attempt-5')",
		}
		for _, statement := range statements {
			if _, err := s.db.Exec(statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	const sha = "0123456789abcdef0123456789abcdef01234567"
	var ready, merged, changes atomic.Bool
	var requests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		rw.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/app/installations/2/access_tokens" {
			if len(strings.Split(r.Header.Get("Authorization"), ".")) != 3 {
				t.Error("missing app JWT")
			}
			fmt.Fprint(rw, `{"token":"test"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("missing installation token")
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/wittawasw/garden/pulls":
			if r.URL.Query().Get("head") != "wittawasw:garden/intent-5/attempt-5" || r.URL.Query().Get("base") != "main" {
				t.Error("unexpected PR lookup")
			}
			fmt.Fprint(rw, "[]")
		case r.Method == "POST" && r.URL.Path == "/repos/wittawasw/garden/pulls":
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["draft"] != true || body["title"] == "" || !strings.Contains(fmt.Sprint(body["body"]), "## Verification") || body["head"] != "garden/intent-5/attempt-5" || body["base"] != "main" {
				t.Errorf("incorrect draft payload: %v", body)
			}
			fmt.Fprint(rw, `{"number":17,"state":"open","draft":true,"updated_at":"2026-12-11T01:00:00Z"}`)
		case r.Method == "GET" && r.URL.Path == "/repos/wittawasw/garden/pulls/17":
			state := "open"
			if merged.Load() {
				state = "closed"
			}
			fmt.Fprintf(rw, `{"number":17,"node_id":"pr17","state":%q,"draft":%t,"merged":%t,"merge_commit_sha":"result-sha","updated_at":"2026-12-11T02:00:00Z","head":{"ref":"garden/intent-5/attempt-5","sha":%q,"repo":{"full_name":"wittawasw/garden"}},"base":{"ref":"main","repo":{"full_name":"wittawasw/garden"}}}`, state, !ready.Load(), merged.Load(), sha)
		case r.URL.Path == "/graphql":
			var request struct{ Query string }
			json.NewDecoder(r.Body).Decode(&request)
			if strings.HasPrefix(request.Query, "mutation") {
				ready.Store(true)
				fmt.Fprint(rw, `{"data":{"markPullRequestReadyForReview":{"pullRequest":{"id":"pr17","isDraft":false}}}}`)
			} else if changes.Load() {
				fmt.Fprint(rw, `{"data":{"node":{"reviewDecision":"CHANGES_REQUESTED"}}}`)
			} else {
				fmt.Fprint(rw, `{"data":{"node":{"reviewDecision":"APPROVED"}}}`)
			}
		case r.Method == "PUT" && r.URL.Path == "/repos/wittawasw/garden/pulls/17/merge":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["sha"] != sha || !ready.Load() || changes.Load() {
				t.Error("unsafe merge")
			}
			merged.Store(true)
			fmt.Fprint(rw, `{"merged":true}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(rw, r)
		}
	}))
	defer api.Close()
	scheduler, err := NewScheduler(s, "", "")
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewWeb(s, scheduler, "garden", "local-password")
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	w.github = githubApp{id: "1", installation: "2", key: key, api: api.URL, webhookSecret: "test-webhook"}
	mux, cookie, csrf := loginTest(t, w)
	var intentID int64
	if err = s.db.QueryRow("SELECT intent_id FROM attempts WHERE id=5").Scan(&intentID); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/intents/%d", intentID)
	send := func(method string, data url.Values) *httptest.ResponseRecorder {
		if method == http.MethodPost {
			data.Set("attempt", "5")
		}
		r := httptest.NewRequest(method, path, strings.NewReader(data.Encode()))
		r.AddCookie(cookie)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, r)
		return rr
	}
	preview := send("GET", nil)
	if preview.Code != 200 || !strings.Contains(preview.Body.String(), "Purpose and scope") || !strings.Contains(preview.Body.String(), "Create draft PR") || requests.Load() != 0 {
		t.Fatalf("incorrect local preview: %d", preview.Code)
	}
	fields := url.Values{"csrf": {csrf}, "action": {"create"}, "title": {"Edited title"}, "body": {"Edited body"}}
	var taskID, hostID int64
	if err = s.db.QueryRow("SELECT id,host_id FROM host_git_tasks WHERE attempt_id=5").Scan(&taskID, &hostID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE host_git_tasks SET state='queued',sha=? WHERE id=?", sha, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE intents SET status='complete' WHERE id=?", intentID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		r := httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"ID":%d,"Operation":"push"}`, taskID)))
		rr := httptest.NewRecorder()
		w.gitResult(rr, r, hostID)
		if rr.Code != 204 {
			t.Fatal(rr.Body.String())
		}
	}
	if rr := send("POST", fields); rr.Code != 303 || requests.Load() != 3 {
		t.Fatal("duplicate creation")
	}
	if !strings.Contains(send("GET", nil).Body.String(), "Mark ready for review") || requests.Load() != 3 {
		t.Fatal("missing draft action")
	}
	action := func(name string) {
		t.Helper()
		rr := send("POST", url.Values{"csrf": {csrf}, "action": {name}})
		if rr.Code != 303 {
			t.Fatalf("%s: %d %s", name, rr.Code, rr.Body.String())
		}
	}
	action("ready")
	if !strings.Contains(send("GET", nil).Body.String(), "Merge into main") {
		t.Fatal("missing merge action")
	}
	changes.Store(true)
	action("check")
	if i, _ := s.intent(intentID); i.Status != "review-blocked" {
		t.Fatal("missing review feedback")
	}
	changes.Store(false)
	action("check")
	if i, _ := s.intent(intentID); i.Status != "complete" {
		t.Fatal("expected verified")
	}
	action("merge")
	if i, _ := s.intent(intentID); i.Status != "done" {
		t.Fatal("expected done")
	}
	beforeWebhook := requests.Load()
	payload := `{"action":"closed","repository":{"full_name":"wittawasw/garden"},"pull_request":{"number":17,"state":"closed","merged":true,"updated_at":"2026-12-11T03:00:00Z","merged_at":"2026-12-11T03:00:00Z","merge_commit_sha":"result-sha"}}`
	mac := hmac.New(sha256.New, []byte("test-webhook"))
	mac.Write([]byte(payload))
	delivery := func(signature string) int {
		r := httptest.NewRequest("POST", "/webhooks/github", strings.NewReader(payload))
		r.Header.Set("X-GitHub-Event", "pull_request")
		r.Header.Set("X-Hub-Signature-256", signature)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, r)
		return rr.Code
	}
	if delivery("sha256=invalid") != 401 {
		t.Fatal("accepted invalid signature")
	}
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if delivery(sig) != 204 || delivery(sig) != 204 || requests.Load() != beforeWebhook {
		t.Fatal("signed delivery failed")
	}
	merged.Store(false) // Stale upstream result must not reopen a merged intent.
	if rr := send("POST", url.Values{"csrf": {csrf}, "action": {"check"}}); rr.Code != 303 {
		t.Fatal("stale manual check failed")
	}
	final := send("GET", nil).Body.String()
	if !strings.Contains(final, "Merged") || !strings.Contains(final, "result-sha") {
		t.Fatal("missing persisted merge result")
	}
}
