package garden

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHostEnrollmentDispatchAndRevocation(t *testing.T) {
	s, _ := testStore(t)
	w := Web{s: s}
	m := http.NewServeMux()
	w.registerHosts(m)
	server := httptest.NewServer(m)
	defer server.Close()
	ctx := context.Background()
	token, err := s.issuePairing()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err = EnrollHost(ctx, dir, server.URL, token); err != nil {
		t.Fatal(err)
	}
	if EnrollHost(ctx, t.TempDir(), server.URL, token) == nil {
		t.Fatal("consumed pairing token enrolled a second host")
	}
	t.Setenv("GARDEN_CODEX", fakeCLI(t, `case "$1" in --version) echo codex-test ;; login) exit 0 ;; *) printf 'verified\n' > host.txt ;; esac`))
	t.Setenv("GARDEN_OPENCODE", filepath.Join(dir, "missing"))
	poll := func() {
		t.Helper()
		if err := RunHost(ctx, dir, true); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	hosts, err := s.listHosts()
	if err != nil || len(hosts) != 1 || len(hosts[0].Runtimes) != 2 {
		t.Fatalf("inventory: %v %v", hosts, err)
	}
	h := hosts[0].ID
	repo := repository(t)
	intent := insertIntent(t, s, repo, "Host smoke", "codex", "test -s host.txt")
	_, err = s.db.Exec("INSERT INTO host_projects(host_id,project_id,repository) SELECT ?,project_id,? FROM intents WHERE id=?", h, repo, intent)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = s.claim(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("local claim took host work: %v", err)
	}
	poll()
	i, _ := s.intent(intent)
	if i.Status != "queued" {
		t.Fatal("disabled runtime took work")
	}
	if err = s.toggleHostRuntime(h, "codex"); err != nil {
		t.Fatal(err)
	}
	poll()
	i, err = s.intent(intent)
	if err != nil || i.Status != "complete" {
		t.Fatalf("host execution: %s %s %v", i.Status, i.Reason, err)
	}
	if b, err := os.ReadFile(filepath.Join(repo, "host.txt")); err != nil || string(b) != "verified\n" {
		t.Fatal("host patch missing", err)
	}
	_, err = s.db.Exec("UPDATE hosts SET revoked=1 WHERE id=?", h)
	if err != nil {
		t.Fatal(err)
	}
	if RunHost(ctx, dir, true) == nil {
		t.Fatal("revoked client retained access")
	}
}
func TestHostCredentialStorage(t *testing.T) {
	s := Store{dir: t.TempDir()}
	c := runtimeCredential{credentialInfo: credentialInfo{Provider: "openai"}, Secret: "test-only-secret"}
	if err := s.saveCredential("codex", c); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(s.credentialsDir("codex"), "openai.json"))
	if err != nil || bytes.Contains(b, []byte(c.Secret)) {
		t.Fatalf("credential exposed: %v", err)
	}
	saved, err := s.credential("codex", "openai")
	if err != nil || saved.Secret != c.Secret {
		t.Fatal("credential did not round trip", err)
	}
	if _, err = hostServer("http://garden.example.org"); err == nil {
		t.Fatal("remote plaintext enrollment allowed")
	}
}

func TestHostDeviceLogin(t *testing.T) {
	s, _ := testStore(t)
	w := Web{s: s}
	m := http.NewServeMux()
	w.registerHosts(m)
	srv := httptest.NewServer(m)
	defer srv.Close()
	ctx := context.Background()
	token, err := s.issuePairing()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err = EnrollHost(ctx, dir, srv.URL, token); err != nil {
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
	c := hostClient{dir: dir, server: srv.URL, key: identity.Key}
	defer c.login.close()
	t.Setenv("GARDEN_OPENCODE", filepath.Join(dir, "missing"))
	t.Setenv("GARDEN_CODEX", fakeCLI(t, `
case "$1" in --version) echo codex-test; exit 0 ;; login) exit 1 ;; esac
while IFS= read -r line; do
 case "$line" in
 *'"method":"initialize"'*) echo '{"id":1,"result":{}}' ;;
 *'"type":"chatgptDeviceCode"'*)
 echo '{"id":2,"result":{"loginId":"device","verificationUrl":"https://auth.openai.com/codex/device","userCode":"VERIFICATION"}}'
 while [ ! -f "$CODEX_HOME/approved" ]; do sleep .05; done
 echo '{"method":"account/login/completed","params":{"loginId":"device","success":true}}' ;;
 esac
done`))
	if err = os.MkdirAll(c.home(), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE hosts SET login_requested=1"); err != nil {
		t.Fatal(err)
	}
	if err = c.step(ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); c.login.status().Code == "" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if err = c.step(ctx); err != nil {
		t.Fatal(err)
	}
	h, err := s.listHosts()
	if err != nil || len(h) != 1 || h[0].LoginCode != "VERIFICATION" || h[0].LoginURL != "https://auth.openai.com/codex/device" {
		t.Fatalf("missing device challenge: %v %v", h, err)
	}
	if err = os.WriteFile(filepath.Join(c.home(), "approved"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); c.login.status().Pending && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if err = c.step(ctx); err != nil {
		t.Fatal(err)
	}
	h, err = s.listHosts()
	if err != nil || h[0].LoginStatus != "Signed in with ChatGPT." || h[0].LoginCode != "" {
		t.Fatalf("unexpected completed login: %v %v", h, err)
	}
}
