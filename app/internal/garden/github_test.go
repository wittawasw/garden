package garden

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublishVerifiedTree(t *testing.T) {
	ctx := context.Background()
	c := hostClient{dir: t.TempDir()}
	root := c.attemptDir(8)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	repo := repository(t)
	checkout := filepath.Join(root, "checkout")
	if b, e := exec.Command("git", "clone", repo, checkout).CombinedOutput(); e != nil {
		t.Fatal(string(b), e)
	}
	base, e := gitOutput(ctx, checkout, "rev-parse", "HEAD")
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(checkout, "accepted.txt"), []byte("verified\n"), 0600); e != nil {
		t.Fatal(e)
	}
	state, e := snapshot(ctx, checkout, "")
	if e != nil {
		t.Fatal(e)
	}
	task := githubTask{ID: 3, Project: 2, Intent: 4, Attempt: 8, Repo: "owner/garden", Target: "main", Operation: "key", Tree: state.tree, Base: strings.TrimSpace(base), Branch: "garden/intent-4/attempt-8"}
	key, e := c.runGitTask(ctx, task)
	if e != nil || !strings.HasPrefix(key.Key, "ssh-ed25519 ") {
		t.Fatal(e)
	}
	task.Operation = "commit"
	first, e := c.runGitTask(ctx, task)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(checkout, "accepted.txt"), []byte("modified later\n"), 0600); e != nil {
		t.Fatal(e)
	}
	second, e := c.runGitTask(ctx, task)
	if e != nil || first.SHA != second.SHA {
		t.Fatal("unstable SHA", e)
	}
	content, e := gitOutput(ctx, filepath.Join(root, "publish.git"), "show", first.SHA+":accepted.txt")
	if e != nil || content != "verified\n" {
		t.Fatal("published unverified worktree", e)
	}
	task.Tree = task.Base
	if _, e = c.runGitTask(ctx, task); e == nil {
		t.Fatal("accepted mismatched verified tree")
	}
}

func TestDeployKeyPushAndCleanup(t *testing.T) {
	ctx := context.Background()
	source := repository(t)
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	if out, err := exec.Command("git", "clone", "--bare", source, remote).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	base, err := gitOutput(ctx, source, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	base = strings.TrimSpace(base)
	if _, err = gitOutput(ctx, remote, "update-ref", "refs/heads/main", base); err != nil {
		t.Fatal(err)
	}
	// Stand in for the SSH transport only; Git still performs real remote ref transactions.
	shim := filepath.Join(root, "ssh")
	script := "#!/bin/sh\nfor last do :; done\ncase \"$last\" in\n git-upload-pack*) exec git-upload-pack " + shellArg(remote) + " ;;\n git-receive-pack*) exec git-receive-pack " + shellArg(remote) + " ;;\n *) exit 1 ;;\nesac\n"
	if err = os.WriteFile(shim, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	g := publishingGit{dir: dir, key: filepath.Join(root, "dedicated")}
	origin := "git@github.com:owner/garden.git"
	probe := "garden/access-check-test"
	if detail, err := g.verify(ctx, origin, "main", probe); err != nil {
		t.Fatal(detail, err)
	}
	if sha, err := g.remoteSHA(ctx, origin, "refs/heads/"+probe); err != nil || sha != "" {
		t.Fatal("probe still exists", sha, err)
	}
	ref := "refs/heads/garden/intent-1/attempt-1"
	if err = g.createBranch(ctx, origin, ref, base); err != nil {
		t.Fatal(err)
	}
	if err = g.createBranch(ctx, origin, ref, base); err != nil {
		t.Fatal("repeated delivery", err)
	}
	other, err := g.run(ctx, "commit-tree", base+"^{tree}", "-p", base, "-m", "second")
	if err != nil {
		t.Fatal(err)
	}
	if err = g.createBranch(ctx, origin, ref, other); err == nil {
		t.Fatal("overwrote an existing attempt branch")
	}
	if sha, err := g.remoteSHA(ctx, origin, ref); err != nil || sha != base {
		t.Fatal(sha, err)
	}
}
