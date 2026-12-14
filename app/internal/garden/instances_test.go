package garden

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeInstances(t *testing.T) {
	s, _ := testStore(t)
	repo := repository(t)
	insertIntent(t, s, repo, "First", "codex", "true")
	insertIntent(t, s, repo, "Second", "codex", "true")
	client, host := testHost(t, s, fakeCLI(t, "exit 0"))
	var first, second, third int64
	if err := s.db.QueryRow("SELECT id FROM host_runtimes WHERE host_id=? AND kind='codex'", host).Scan(&first); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]*int64{"second": &second, "third": &third} {
		if err := s.db.QueryRow("INSERT INTO host_runtimes(host_id,name,kind,version,enabled,ready) VALUES(?,?,'codex','1',1,1) RETURNING id", host, name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	claim := func() hostReply {
		t.Helper()
		if err := s.requestInstall(host, third, false); err != nil {
			t.Fatal(err)
		}
		var reply hostReply
		report := hostReport{RuntimeID: third, Runtimes: []hostRuntime{{Kind: "codex"}}}
		if err := client.post(ctx, "poll", client.key, report, &reply); err != nil || reply.Operation == "" {
			t.Fatalf("install %+v %v", reply, err)
		}
		return reply
	}
	install := claim()
	if err := s.requestInstall(host, third, false); err != nil {
		t.Fatal(err)
	}
	heartbeat := installReport{ID: third, Operation: install.Operation}
	if err := client.post(ctx, "install", client.key, heartbeat, nil); err != nil {
		t.Fatal(err)
	}
	var jobs []*hostJob
	for _, id := range []int64{first, second} {
		i, p, a, err := s.claimRuntime(host, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err = s.claimRuntime(host, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("duplicate claim: %v", err)
		}
		j, err := s.prepareHostJob(ctx, host, i, p, a)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(client.attemptDir(j.Attempt), "checkout")
		if err = client.checkout(ctx, j, dir); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, "unique"), []byte(i.Title), 0600); err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j)
	}
	if jobs[0].Intent == jobs[1].Intent {
		t.Fatal("duplicate intent")
	}
	client.cleanupCheckout(ctx, jobs[0].Attempt)
	data, err := os.ReadFile(filepath.Join(client.attemptDir(jobs[1].Attempt), "checkout", "unique"))
	if err != nil || string(data) != jobs[1].Task.Title {
		t.Fatalf("other checkout changed: %s %v", data, err)
	}
	if err = s.requestInstall(host, third, true); err != nil {
		t.Fatal(err)
	}
	replacement := claim()
	if err = client.post(ctx, "install", client.key, heartbeat, nil); err == nil {
		t.Fatal("accepted stale heartbeat")
	}
	if _, err = s.db.Exec("UPDATE host_runtimes SET lease=1 WHERE id=?", third); err != nil {
		t.Fatal(err)
	}
	if err = s.expireInstalls(); err != nil {
		t.Fatal(err)
	}
	var status string
	if err = s.db.QueryRow("SELECT setup_status FROM host_runtimes WHERE id=?", third).Scan(&status); err != nil || status != "Timed out" {
		t.Fatalf("lease: %s %v", status, err)
	}
	if claim().Operation == replacement.Operation {
		t.Fatal("reused operation")
	}
}

func TestManagedInstallRetryAndRollback(t *testing.T) {
	s, _ := testStore(t)
	client, host := testHost(t, s, fakeCLI(t, "exit 0"))
	rt := hostRuntime{Name: "extra", Kind: "codex"}
	if err := s.db.QueryRow("INSERT INTO host_runtimes(host_id,name,kind,version) VALUES(?,?,?,'') RETURNING id", host, rt.Name, rt.Kind).Scan(&rt.ID); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(`#!/bin/sh
set -eu
if [ -f fail ]; then exit 1; fi
if [ ! -f attempted ]; then
 touch attempted
 echo ECONNRESET >&2
 exit 1
fi
mkdir -p "$4/bin"
printf '#!/bin/sh\necho managed\n' > "$4/bin/codex"
chmod +x "$4/bin/codex"
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	worker := hostClient{dir: t.TempDir(), root: client.dir, server: client.server, key: client.key, instance: rt}
	run := func(want string) {
		t.Helper()
		if err := worker.runInstance(context.Background(), true); err != nil {
			t.Fatal(err)
		}
		var status string
		if err := s.db.QueryRow("SELECT setup_status FROM host_runtimes WHERE id=?", rt.ID).Scan(&status); err != nil || !strings.HasPrefix(status, want) {
			t.Fatalf("status %q, want %q, error %v", status, want, err)
		}
	}
	if err := s.requestInstall(host, rt.ID, false); err != nil {
		t.Fatal(err)
	}
	run("Pending")
	run("Installed")
	installed, err := filepath.EvalSymlinks(worker.binary("codex"))
	if err != nil || !strings.HasPrefix(installed, worker.dir+"/") {
		t.Fatalf("binary %q %v", installed, err)
	}
	if err = os.WriteFile(filepath.Join(worker.dir, "fail"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.requestInstall(host, rt.ID, false); err != nil {
		t.Fatal(err)
	}
	run("Failed")
	if current, err := filepath.EvalSymlinks(worker.binary("codex")); err != nil || current != installed {
		t.Fatalf("lost previous install: %s %v", current, err)
	}
}
