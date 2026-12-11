package garden

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNamedOpenCodeAgentUsesQueuedSettings(t *testing.T) {
	t.Setenv("PROJECT_MODEL", "")
	t.Setenv("UNSELECTED", "")
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	store, _ := testStore(t)
	repo := repository(t)
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("PROJECT_MODEL=fixture\nUNSELECTED=private\n"), 0600); err != nil {
		t.Fatal(err)
	}
	project, err := store.db.Exec("INSERT INTO projects(name,path) VALUES ('Project',?)", repo)
	if err != nil {
		t.Fatal(err)
	}
	projectID, _ := project.LastInsertId()
	cli := fakeCLI(t, `
case "$1" in
  --version) echo 1.18.31 ;;
  models) printf '%s\n' provider/first provider/second ;;
  run)
    [ "${PROJECT_MODEL-}" = fixture ]
    [ -z "${UNSELECTED-}" ]
    [ "$FIXTURE_TOKEN" = test-only-value ]
    grep -q "Use pinned instructions." "$XDG_CONFIG_HOME/opencode/skills/check-project/SKILL.md"
    [ "$OPENCODE_DISABLE_PROJECT_CONFIG" = 1 ]
    [ ! -e opencode.json ]
    case "$OPENCODE_CONFIG_CONTENT" in *'"model":"provider/second"'*) ;; *) exit 61 ;; esac
    case " $* " in *" --model provider/first "*) ;; *) exit 62 ;; esac
    case "$*" in *"Original prompt"*"review-skill"*) ;; *) exit 63 ;; esac
    printf '%s\n' '{"type":"text","sessionID":"profile-session","part":{"text":"Finished"}}'
    ;;
esac
`)
	scheduler, err := NewScheduler(store, "", cli)
	if err != nil {
		t.Fatal(err)
	}
	web, err := NewWeb(store, scheduler, "garden", "local-password")
	if err != nil {
		t.Fatal(err)
	}
	mux, cookie, csrf := loginTest(t, web)
	request := func(method, path string, fields url.Values, status int) string {
		t.Helper()
		if fields == nil {
			fields = url.Values{}
		}
		fields.Set("csrf", csrf)
		req := httptest.NewRequest(method, path, strings.NewReader(fields.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if path == "/intents" {
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			for key := range fields {
				if err := form.WriteField(key, fields.Get(key)); err != nil {
					t.Fatal(err)
				}
			}
			if err := form.Close(); err != nil {
				t.Fatal(err)
			}
			req = httptest.NewRequest(method, path, &body)
			req.Header.Set("Content-Type", form.FormDataContentType())
		}
		req.AddCookie(cookie)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s: got %d, want %d\n%s", method, path, res.Code, status, res.Body.String())
		}
		if status == http.StatusSeeOther {
			return res.Header().Get("Location")
		}
		return res.Body.String()
	}
	request("POST", "/agents/runtimes/opencode", url.Values{
		"binary": {cli}, "config": {`{"model":"provider/second","plugin":[]}`},
	}, 303)
	if html := request("GET", "/agents/new", nil, 200); !strings.Contains(html, `<select name="runtime" required>`) ||
		!strings.Contains(html, `<option value="opencode">OpenCode CLI · Garden server</option>`) || strings.Contains(html, `<option value="codex">`) {
		t.Fatal("runtime picker should list the configured runtime")
	}
	if err := store.saveRuntime(agentRuntime{Kind: "codex", Binary: cli, AuthMode: "chatgpt", Config: "{}"}); err != nil {
		t.Fatal(err)
	}
	html := request("GET", "/agents/new", nil, 200)
	for _, kind := range []string{"codex", "opencode"} {
		if !strings.Contains(html, `<option value="`+kind+`">`) {
			t.Fatalf("runtime picker is missing %s", kind)
		}
	}
	manifest := "---\nname: check-project\ndescription: Check project settings\n---\nUse pinned instructions.\n"
	request("POST", "/skills", url.Values{"name": {"check-project"}, "action": {"save"}, "manifest": {manifest}, "required": {"PROJECT_MODEL"}}, 303)
	for _, path := range []string{"/skills", "/skills/check-project", "/skills/library/new", "/skills/check-project/edit"} {
		html := request("GET", path, nil, 200)
		wantEditor := path == "/skills/library/new" || strings.HasSuffix(path, "/edit")
		if strings.Contains(html, `name="manifest"`) != wantEditor {
			t.Fatalf("unexpected skill editor on %s", path)
		}
	}
	if html := request("GET", "/skills/check-project", nil, 200); !strings.Contains(html, "Use pinned instructions.") {
		t.Fatal("skill editor did not display manifest")
	}
	varsPath := fmt.Sprintf("/projects/%d/variables", projectID)
	request("POST", varsPath, url.Values{"name": {"FIXTURE_TOKEN"}, "scope": {"both"}, "source": {"stored"}, "value": {"test-only-value"}}, 303)
	if html := request("GET", varsPath, nil, 200); !strings.Contains(html, "FIXTURE_TOKEN") || strings.Contains(html, "test-only-value") {
		t.Fatal("incorrect variable display")
	}
	request("POST", fmt.Sprintf("/projects/%d/agent-env", projectID), url.Values{"agent_env": {"PROJECT_MODEL"}}, 303)
	if html := request("GET", "/agents/new?runtime=opencode", nil, 200); !strings.Contains(html, "provider/first") ||
		!strings.Contains(html, `value="OpenCode CLI" readonly`) || !strings.Contains(html, `href="/agents/new">Change runtime</a>`) {
		t.Fatal("agent form did not identify the selected runtime or render its model catalog")
	}
	p := url.Values{"name": {"Reviewer"}, "prompt": {"Original prompt"}, "skills": {"review-skill"}, "managed": {"check-project"}}
	request("POST", "/agents/new?runtime=opencode", p, 400)
	p.Set("model", "provider/first")
	request("POST", "/agents/new?runtime=opencode", p, 303)
	if html := request("GET", "/agents/1", nil, 200); !strings.Contains(html, `data-resource-view="details"`) || !strings.Contains(html, `href="/agents/edit/1">Edit</a>`) {
		t.Fatal("agent details did not link to the edit form")
	}
	if html := request("GET", "/agents/edit/1", nil, 200); !strings.Contains(html, `data-resource-view="edit"`) || !strings.Contains(html, `value="Reviewer"`) {
		t.Fatal("agent edit did not load the saved agent")
	}
	request("POST", "/intents", url.Values{
		"project": {fmt.Sprint(projectID)}, "agent": {"1"}, "title": {"Review a fixture"},
		"goal": {"Review it"}, "check": {`test -z "${PROJECT_MODEL-}" && test -z "${OPENCODE_CONFIG_CONTENT-}"`}, "budget": {"3"},
		"action": {"queue"},
	}, 303)
	request("POST", "/skills/check-project", url.Values{"action": {"archive"}}, 303)
	p.Del("managed")
	p.Set("model", "provider/second")
	p.Set("prompt", "Changed prompt")
	request("POST", "/agents/1", p, 303)
	startScheduler(t, scheduler)
	i := waitForIntent(t, store, 1, "complete")
	if i.Profile.Model != "provider/first" || i.Profile.Prompt != "Original prompt" {
		t.Fatalf("profile changed after queuing: %+v", i.Profile)
	}
}

func TestCodexModelPickerAndChatGPTSignIn(t *testing.T) {
	store, _ := testStore(t)
	cli := fakeCLI(t, `
if [ "$1" = login ]; then exit 1; fi
[ "$1" = app-server ]
[ -n "$CODEX_HOME" ]
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) echo '{"id":1,"result":{}}' ;;
    *'"method":"account/login/start"'*)
      echo '{"id":2,"result":{"loginId":"login","authUrl":"https://auth.openai.com/authorize"}}'
      echo '{"method":"account/login/completed","params":{"loginId":"login","success":true}}'
      ;;
    *'"method":"model/list"'*) echo '{"id":2,"result":{"data":[{"model":"model-one"},{"model":"model-two"}],"nextCursor":null}}' ;;
  esac
done
`)
	r := agentRuntime{Kind: "codex", Binary: cli, AuthMode: "chatgpt", Config: "{}"}
	if err := store.saveRuntime(r); err != nil {
		t.Fatal(err)
	}
	models, err := store.runtimeModels(context.Background(), r)
	if err != nil || strings.Join(models, ",") != "model-one,model-two" {
		t.Fatalf("models = %v, error = %v", models, err)
	}
	launch, err := store.launch(context.Background(), r, Project{}, "")
	if err != nil {
		t.Fatal(err)
	}
	var login codexLogin
	t.Cleanup(login.close)
	login.start(launch, "chatgpt")
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(15 * time.Millisecond) {
		if status := login.status(); !status.Pending {
			if status.Status != "Signed in with ChatGPT." || status.URL != "" {
				t.Fatalf("unexpected login result: %+v", status)
			}
			return
		}
	}
	t.Fatal("sign-in did not complete")
}

func TestCredentialReplacementAndProxy(t *testing.T) {
	const secret = "opaque-provider-credential"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer upstream.Close()
	previousTransport := http.DefaultTransport
	http.DefaultTransport = upstream.Client().Transport
	defer func() { http.DefaultTransport = previousTransport }()
	store, _ := testStore(t)
	if err := store.saveRuntime(agentRuntime{Kind: "opencode", Binary: "/bin/sh", AuthMode: "provider", Config: "{}"}); err != nil {
		t.Fatal(err)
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
	save := func(value string, expected int) {
		t.Helper()
		fields := url.Values{"csrf": {csrf}, "provider": {"test"}, "header": {"bearer"},
			"endpoint": {upstream.URL + "/v1"}, "secret": {value}}
		req := httptest.NewRequest("POST", "/agents/runtimes/opencode/credentials", strings.NewReader(fields.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != expected || strings.Contains(res.Body.String(), value) {
			t.Fatalf("credential save returned HTTP %d, want %d", res.Code, expected)
		}
	}
	save(secret, 303)
	save("rejected-provider-credential", 400)
	req := httptest.NewRequest("GET", "/agents/runtimes/opencode", nil)
	req.AddCookie(cookie)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != 200 || strings.Contains(res.Body.String(), secret) || !strings.Contains(res.Body.String(), "Saved") {
		t.Fatal("credential page must show status only")
	}
	c, err := store.credential("opencode", "test")
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, closeProxy, err := c.proxy()
	if err != nil {
		t.Fatal(err)
	}
	defer closeProxy()
	resp, err := http.Get(proxyURL + "/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("provider proxy returned HTTP %d", resp.StatusCode)
	}
}

func TestOpenCodeConfigImportProtectsInlineCredentials(t *testing.T) {
	const secret = "fixture-provider-key-private"
	store, _ := testStore(t)
	cli := fakeCLI(t, `echo 1.18.31`)
	scheduler, err := NewScheduler(store, "", cli)
	if err != nil {
		t.Fatal(err)
	}
	web, err := NewWeb(store, scheduler, "garden", "local-password")
	if err != nil {
		t.Fatal(err)
	}
	mux, cookie, csrf := loginTest(t, web)
	save := func(config string) {
		t.Helper()
		data := url.Values{"csrf": {csrf}, "binary": {cli}, "config": {config}}
		req := httptest.NewRequest("POST", "/agents/runtimes/opencode", strings.NewReader(data.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusSeeOther || strings.Contains(res.Body.String(), secret) {
			t.Fatalf("runtime import returned HTTP %d", res.Code)
		}
	}
	save(`{"provider":{"fixture":{"options":{"apiKey":"` + secret + `","headers":{"Authorization":"Bearer {env:FIXTURE_TOKEN}","X-API-Key":"{file:/tmp/fixture-key}"}}}}}`)
	r, err := store.runtime("opencode")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.Config, secret) || !strings.Contains(r.Config, "{garden-credential:") ||
		!strings.Contains(r.Config, "Bearer {env:FIXTURE_TOKEN}") || !strings.Contains(r.Config, "{file:/tmp/fixture-key}") {
		t.Fatal("saved config failed to protect the literal key or preserve references")
	}
	save(r.Config)
	req := httptest.NewRequest("GET", "/agents/runtimes/opencode", nil)
	req.AddCookie(cookie)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != http.StatusOK || strings.Contains(res.Body.String(), secret) ||
		!strings.Contains(res.Body.String(), "{garden-credential:") {
		t.Fatal("runtime page exposed the raw key or hid the saved reference")
	}
	files, err := os.ReadDir(store.openCodeConfigCredentialsDir())
	if err != nil || len(files) != 1 {
		t.Fatalf("private credential file count = %d, err = %v", len(files), err)
	}
	path := filepath.Join(store.openCodeConfigCredentialsDir(), files[0].Name())
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != secret {
		t.Fatal("could not recover the imported OpenCode key from private storage")
	}
	info, err := files[0].Info()
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("imported credential file must be owner-only")
	}
	launch, err := store.launch(context.Background(), r, Project{}, "fixture/demo")
	if err != nil {
		t.Fatal(err)
	}
	defer launch.close()
	env := strings.Join(launch.env, "\n")
	if strings.Contains(env, secret) || !strings.Contains(env, "{file:"+path+"}") {
		t.Fatal("OpenCode launch must receive a file reference")
	}
}
