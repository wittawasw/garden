package garden

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// GitHub publishes this key at https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/githubs-ssh-key-fingerprints
const githubHostKey = "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n"

func shellArg(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
func (c *hostClient) deployKey(project int64, repo string) string {
	return filepath.Join(c.hostRoot(), "deploy-keys", strconv.FormatInt(project, 10), repo, "id_ed25519")
}
func ensureDeployKey(ctx context.Context, path, repo string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		name, _ := os.Hostname()
		cmd := exec.CommandContext(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "Garden - "+name+" - "+repo, "-f", path)
		if err = cmd.Run(); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	pub, err := exec.CommandContext(ctx, "ssh-keygen", "-y", "-f", path).Output()
	return strings.TrimSpace(string(pub)), err
}

type publishingGit struct{ dir, key string }

func (g publishingGit) run(ctx context.Context, args ...string) (string, error) {
	// Use a host-owned Git directory and an explicit SSH identity for all network operations.
	known := filepath.Join(filepath.Dir(g.key), "github_known_hosts")
	if err := os.WriteFile(known, []byte(githubHostKey), 0600); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "user.name=Garden", "-c", "user.email=garden@localhost", "-C", g.dir}, args...)...)
	ssh := "ssh -F /dev/null -o BatchMode=yes -o IdentitiesOnly=yes -o IdentityAgent=none -o StrictHostKeyChecking=yes -o GlobalKnownHostsFile=/dev/null -o ConnectTimeout=15 -o UserKnownHostsFile=" + shellArg(known) + " -i " + shellArg(g.key)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ALLOW_PROTOCOL=ssh", "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=" + ssh}
	b, err := cmd.CombinedOutput()
	out := strings.TrimSpace(string(b))
	if err != nil {
		return "", fmt.Errorf("git %s: %s (%w)", args[0], clip(out, 1200), err)
	}
	return out, nil
}
func (g publishingGit) remoteSHA(ctx context.Context, remote, ref string) (string, error) {
	out, err := g.run(ctx, "ls-remote", "--refs", remote, ref)
	if err != nil || out == "" {
		return "", err
	}
	sha, name, ok := strings.Cut(out, "\t")
	if !ok || name != ref || !gitSHA.MatchString(sha) {
		return "", errors.New("unexpected remote ref")
	}
	return sha, nil
}
func (g publishingGit) createBranch(ctx context.Context, remote, ref, sha string) error {
	prior, err := g.remoteSHA(ctx, remote, ref)
	if err != nil {
		return err
	}
	if prior == sha {
		return nil
	}
	if prior != "" {
		return errors.New("branch exists at another commit")
	}
	if _, err = g.run(ctx, "push", "--force-with-lease="+ref+":", remote, sha+":"+ref); err != nil {
		return err
	}
	actual, err := g.remoteSHA(ctx, remote, ref)
	if err != nil {
		return err
	}
	if actual != sha {
		return errors.New("remote SHA differs after push")
	}
	return nil
}
func (g publishingGit) verify(ctx context.Context, remote, target, branch string) (string, error) {
	if _, err := g.run(ctx, "init", "--bare"); err != nil {
		return "", err
	}
	if _, err := g.run(ctx, "fetch", "--no-tags", "--depth=1", remote, "refs/heads/"+target); err != nil {
		return "Read failed", err
	}
	sha, err := g.run(ctx, "rev-parse", "FETCH_HEAD")
	if err != nil {
		return "Read failed", err
	}
	ref := "refs/heads/" + branch
	if err = g.createBranch(ctx, remote, ref, sha); err != nil {
		return "Read OK. Push failed", err
	}
	if _, err = g.run(ctx, "push", "--force-with-lease="+ref+":"+sha, remote, ":"+ref); err != nil {
		return "Read and push OK. Cleanup failed for " + branch, err
	}
	actual, err := g.remoteSHA(ctx, remote, ref)
	if err != nil || actual != "" {
		return "Read and push OK", errors.New("could not confirm removal of " + branch)
	}
	return "Read OK. Push OK. Cleanup OK.", nil
}
func (c *hostClient) runGitTask(ctx context.Context, t githubTask) (githubResult, error) {
	r := githubResult{ID: t.ID, Operation: t.Operation}
	repo, err := githubRepo(t.Repo)
	if err != nil || repo != t.Repo || t.Project <= 0 || !validTarget(t.Target) {
		return r, errors.New("invalid GitHub assignment")
	}
	key := c.deployKey(t.Project, repo)
	remote := "git@github.com:" + repo + ".git"
	if t.Operation == "key" {
		r.Key, err = ensureDeployKey(ctx, key, repo)
		return r, err
	}
	if _, err = os.Stat(key); err != nil {
		return r, err
	}
	if t.Operation == "verify" {
		if !strings.HasPrefix(t.Branch, "garden/access-check-") {
			return r, errors.New("invalid access-check branch")
		}
		dir, err := os.MkdirTemp(c.dir, "access-check-")
		if err != nil {
			return r, err
		}
		defer os.RemoveAll(dir)
		r.Detail, err = (publishingGit{dir, key}).verify(ctx, remote, t.Target, t.Branch)
		return r, err
	}
	if t.Attempt <= 0 || !gitSHA.MatchString(t.Tree) || !gitSHA.MatchString(t.Base) || t.Branch != fmt.Sprintf("garden/intent-%d/attempt-%d", t.Intent, t.Attempt) {
		return r, errors.New("invalid attempt publication")
	}
	root := c.attemptDir(t.Attempt)
	dir := filepath.Join(root, "publish.git")
	g := publishingGit{dir, key}
	switch t.Operation {
	case "commit":
		if err = os.MkdirAll(dir, 0700); err != nil {
			return r, err
		}
		if _, err = g.run(ctx, "init", "--bare"); err != nil {
			return r, err
		}
		objects, e := gitOutput(ctx, filepath.Join(root, "checkout"), "rev-parse", "--path-format=absolute", "--git-path", "objects")
		if e != nil {
			return r, e
		}
		if err = os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(objects), 0600); err != nil {
			return r, err
		}
		ref := "refs/garden/verified"
		sha, e := g.run(ctx, "rev-parse", "--verify", ref)
		if e != nil {
			sha, err = g.run(ctx, "commit-tree", t.Tree, "-p", t.Base, "-m", fmt.Sprintf("Garden intent %d (attempt %d)", t.Intent, t.Attempt))
			if err != nil {
				return r, err
			}
			if _, err = g.run(ctx, "update-ref", ref, sha); err != nil {
				return r, err
			}
		}
		expected, err := g.run(ctx, "show", "-s", "--format=%T %P", sha)
		if err != nil || expected != t.Tree+" "+t.Base {
			return r, errors.New("commit does not match the verified tree and base")
		}
		r.SHA = sha
		return r, nil
	case "push":
		if !gitSHA.MatchString(t.SHA) {
			return r, errors.New("missing recorded commit")
		}
		target, e := g.remoteSHA(ctx, remote, "refs/heads/"+t.Target)
		if e != nil {
			return r, e
		}
		if target != t.Base {
			existing, e := g.remoteSHA(ctx, remote, "refs/heads/"+t.Branch)
			if e != nil || existing != t.SHA {
				return r, errors.New("target branch changed since checkout")
			}
		}
		err = g.createBranch(ctx, remote, "refs/heads/"+t.Branch, t.SHA)
		if err == nil {
			r.Detail = "Remote commit verified"
		}
		return r, err
	default:
		return r, errors.New("unknown Git task")
	}
}
func (c *hostClient) handleGit(ctx context.Context, t githubTask) error {
	bounded, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	r, err := c.runGitTask(bounded, t)
	if err != nil {
		r.Failed = true
		r.Detail = strings.TrimSpace(r.Detail + " " + err.Error())
	}
	if err := c.post(ctx, "git-result", c.key, r, nil); err != nil {
		return err
	}
	if !r.Failed && t.Operation == "push" {
		c.cleanupCheckout(ctx, t.Attempt)
	}
	return nil
}
