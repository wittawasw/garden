package garden

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Only Git administration shares a lock. Jobs run outside the critical section.
var projectLocks sync.Map

func lockProject(path string) func() {
	value, _ := projectLocks.LoadOrStore(path, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	lock.Lock()
	return lock.Unlock
}

func (c *hostClient) checkout(ctx context.Context, j *hostJob, dir string) error {
	project := filepath.Join(c.hostRoot(), "projects", fmt.Sprint(j.Project))
	cache := filepath.Join(project, "repository.git")
	unlock := lockProject(cache)
	defer unlock()
	if err := os.MkdirAll(project, 0700); err != nil {
		return err
	}
	if _, err := gitOutput(ctx, project, "init", "--bare", cache); err != nil {
		return err
	}
	remote := j.Repository
	fetch := func(args ...string) (string, error) { return gitOutput(ctx, cache, args...) }
	if repo, e := githubRepo(remote); e == nil && repo == j.PublishRepo {
		remote = "git@github.com:" + repo + ".git"
		g := publishingGit{cache, c.deployKey(j.Project, repo)}
		fetch = func(args ...string) (string, error) { return g.run(ctx, args...) }
	}
	if _, err := fetch("-c", "protocol.ext.allow=never", "fetch", "--no-auto-maintenance", "--no-tags", "--", remote, "+refs/heads/*:refs/remotes/source/*", "+refs/tags/*:refs/tags/*", "HEAD"); err != nil {
		return err
	}
	if !gitSHA.MatchString(j.Base) {
		return fmt.Errorf("invalid base revision")
	}
	branch := fmt.Sprintf("garden/intent-%d/attempt-%d", j.Intent, j.Attempt)
	_, err := gitOutput(ctx, cache, "-c", "core.hooksPath=/dev/null", "worktree", "add", "-b", branch, dir, j.Base)
	return err
}

func (c *hostClient) cleanupCheckout(ctx context.Context, attempt int64) {
	dir := filepath.Join(c.attemptDir(attempt), "checkout")
	common, err := gitOutput(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	cache := strings.TrimSpace(common)
	if err != nil || filepath.Dir(filepath.Dir(cache)) != filepath.Join(c.hostRoot(), "projects") || filepath.Base(cache) != "repository.git" {
		return
	}
	unlock := lockProject(cache)
	defer unlock()
	branch, _ := gitOutput(ctx, dir, "symbolic-ref", "--short", "HEAD")
	branch = strings.TrimSpace(branch)
	if _, err = gitOutput(ctx, cache, "worktree", "remove", "--force", dir); err == nil && strings.HasPrefix(branch, "garden/intent-") && strings.HasSuffix(branch, fmt.Sprintf("/attempt-%d", attempt)) {
		_, _ = gitOutput(ctx, cache, "branch", "-D", branch)
	}
}
