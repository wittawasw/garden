package garden

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type hostJob struct {
	PublishRepo               string
	RecheckQuota              bool
	Setup                     string
	Attempt, Intent, Project  int64
	Repository, Base, Session string
	Patch                     []byte
	Task                      Intent
	Runtime                   agentRuntime
	Env                       []string
	Credentials               []runtimeCredential
	Files                     map[string][]byte
}
type hostOutcome struct {
	Attempt                         int64
	Base, Session, Log, Error, Tree string
	Patch                           []byte
	Passed, Changed                 bool
	Quota                           *codexHold
}

const hostPatchLimit = 24 << 20

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err = cmd.Start(); err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(output, hostPatchLimit+1))
	if len(b) > hostPatchLimit {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return "", errors.New("Git patch exceeds the 24 MiB host transfer limit")
	}
	if wait := cmd.Wait(); wait != nil {
		return "", fmt.Errorf("git %s: %s", args[0], clip(stderr.String(), 1000))
	}
	return string(b), err
}
func applyPatch(ctx context.Context, dir, patch string) error {
	if patch == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "apply", "--binary", "--whitespace=nowarn", "-")
	cmd.Stdin = strings.NewReader(patch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("apply host patch: %w: %s", err, clip(string(out), 1000))
	}
	return nil
}
func (s *Store) prepareHostJob(ctx context.Context, host int64, i Intent, p Project, a Attempt) (*hostJob, error) {
	j := &hostJob{Attempt: a.ID, Intent: i.ID, Project: p.ID, Task: i, Files: map[string][]byte{}}
	if err := s.db.QueryRow("SELECT repository,setup_command FROM host_projects WHERE host_id=? AND project_id=?", host, p.ID).Scan(&j.Repository, &j.Setup); err != nil {
		return nil, err
	}
	dir := s.workPath(i.ID)
	if _, err := os.Stat(filepath.Join(dir, ".git")); errors.Is(err, os.ErrNotExist) {
		ref := i.Base
		if ref == "" {
			ref = "HEAD"
		}
		if _, err = gitOutput(ctx, p.Path, "worktree", "add", "--detach", dir, ref); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	state, err := snapshot(ctx, dir, "")
	if err != nil {
		return nil, err
	}
	j.Base = i.Base
	if j.Base == "" {
		j.Base = state.head
	}
	if _, err = s.db.Exec("UPDATE intents SET base=? WHERE id=?", j.Base, i.ID); err != nil {
		return nil, err
	}
	patch, err := gitOutput(ctx, dir, "diff", "--binary", "--no-ext-diff", "--no-textconv", j.Base, state.tree)
	if err != nil {
		return nil, err
	}
	j.Patch = []byte(patch)
	if _, err = s.db.Exec("UPDATE attempts SET tree=? WHERE id=?", state.tree, a.ID); err != nil {
		return nil, err
	}
	// Sessions belong to one CLI installation.
	var sameRuntime sql.NullInt64
	if err = s.db.QueryRow("SELECT runtime_id=(SELECT runtime_id FROM attempts WHERE id=?) FROM attempts WHERE intent_id=? AND id<? ORDER BY id DESC LIMIT 1", a.ID, i.ID, a.ID).Scan(&sameRuntime); err == nil && sameRuntime.Valid && sameRuntime.Int64 == 1 {
		j.Session = a.Session
	}
	j.Runtime, err = s.runtime(i.Agent)
	if err != nil {
		return nil, err
	}
	var mode string
	if err = s.db.QueryRow("SELECT auth_mode FROM host_runtimes WHERE id=(SELECT runtime_id FROM attempts WHERE id=?)", a.ID).Scan(&mode); err != nil {
		return nil, err
	}
	if mode != "runtime" {
		j.Runtime.AuthMode = mode
	}
	j.Runtime.Binary = i.Agent
	j.Env, err = s.runtimeVariables(p, i.Agent)
	if err != nil {
		return nil, err
	}
	if err = checkRequirements(i.Profile, j.Env); err != nil {
		return nil, err
	}
	if i.Image != "" {
		b, e := os.ReadFile(s.imagePath(i.Image))
		if e != nil {
			return nil, e
		}
		j.Files[filepath.Join("images", filepath.Base(i.Image))] = b
	}
	for _, pin := range i.Profile.Pinned {
		err = filepath.WalkDir(s.revisionDir(pin), func(path string, d fs.DirEntry, e error) error {
			if e != nil || d.IsDir() {
				return e
			}
			if !d.Type().IsRegular() {
				return errors.New("Unsupported managed skill file")
			}
			rel, e := filepath.Rel(s.dir, path)
			if e != nil {
				return e
			}
			b, e := os.ReadFile(path)
			j.Files[rel] = b
			return e
		})
		if err != nil {
			return nil, err
		}
	}
	if i.Agent == "codex" && j.Runtime.AuthMode == "chatgpt" {
		err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM codex_quota_holds WHERE runtime='codex' AND runtime_id IN (0,(SELECT runtime_id FROM attempts WHERE id=?)))", a.ID).Scan(&j.RecheckQuota)
		if err != nil {
			return nil, err
		}

	}
	if i.Agent == "codex" && j.Runtime.AuthMode == "api" {
		c, e := s.credential("codex", "openai")
		if e != nil {
			return nil, e
		}
		j.Credentials = []runtimeCredential{c}
	}
	if i.Agent == "opencode" {
		config, e := cleanOpenCodeConfig(j.Runtime.Config)
		if e != nil {
			return nil, e
		}
		e = rewriteOpenCodeCredentials(config, func(v string) (string, error) {
			ref, e := s.resolveOpenCodeCredential(v)
			if e != nil || !strings.HasPrefix(v, openCodeCredentialPrefix) {
				return ref, e
			}
			path := strings.TrimSuffix(strings.TrimPrefix(ref, "{file:"), "}")
			b, e := os.ReadFile(path)
			if e != nil {
				return "", e
			}
			return string(b), nil
		})
		if e != nil {
			return nil, e
		}
		raw, e := json.Marshal(config)
		if e != nil {
			return nil, e
		}
		j.Runtime.Config = string(raw)
		creds, e := s.credentialList(i.Agent)
		if e != nil {
			return nil, e
		}
		provider, _, _ := strings.Cut(i.Profile.Model, "/")
		for _, info := range creds {
			if provider != "" && provider != info.Provider {
				continue
			}
			c, e := s.credential(i.Agent, info.Provider)
			if e != nil {
				return nil, e
			}
			j.Credentials = append(j.Credentials, c)
		}
	}
	if err = s.planPublication(host, j); err != nil {
		return nil, err
	}
	err = s.db.QueryRow("SELECT repo FROM host_git_tasks WHERE attempt_id=?", a.ID).Scan(&j.PublishRepo)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return j, nil
}
func (w *Web) hostResult(rw http.ResponseWriter, r *http.Request, id int64) {
	var result hostOutcome
	if !decodeHost(rw, r, &result, 48<<20) {
		return
	}
	// Serialize duplicate delivery through integration and database finalization.
	w.hostFinish.Lock()
	defer w.hostFinish.Unlock()
	var a Attempt
	var status string
	err := w.s.db.QueryRow("SELECT id,intent_id,status,tree FROM attempts WHERE id=? AND host_id=?", result.Attempt, id).Scan(&a.ID, &a.IntentID, &status, &a.Tree)
	if err != nil {
		w.fail(rw, err)
		return
	}
	if status != "running" {
		w.confirmResult(rw, result.Attempt)
		return
	}
	i, err := w.s.intent(a.IntentID)
	if err != nil {
		w.fail(rw, err)
		return
	}
	if result.Base != i.Base || len(result.Patch) > hostPatchLimit {
		http.Error(rw, "Invalid attempt base or patch", 400)
		return
	}
	var path string
	if err = w.s.db.QueryRow("SELECT path FROM projects WHERE id=?", i.ProjectID).Scan(&path); err != nil {
		w.fail(rw, err)
		return
	}
	if err = os.WriteFile(w.s.logPath(a.ID), []byte(result.Log), 0600); err != nil {
		w.fail(rw, err)
		return
	}
	parsed := readAgentLog(w.s.logPath(a.ID))
	a.Summary = parsed.summary
	a.Session = parsed.session
	if a.Session == "" {
		a.Session = result.Session
	}
	if i.Agent == "codex" {
		a.codexUsage = parsed.usage
	}
	dir := w.s.workPath(i.ID)
	state, err := snapshot(r.Context(), dir, i.Base)
	if err != nil {
		w.fail(rw, err)
		return
	}
	// The returned patch is incremental against the checkpoint sent for this attempt.
	if state.tree != result.Tree && (len(result.Patch) > 0 || result.Passed) {
		if state.tree != a.Tree {
			err = errors.New("Garden worktree changed while the host was running")
		} else {
			err = applyPatch(r.Context(), dir, string(result.Patch))
		}
	}
	if err == nil {
		state, err = snapshot(r.Context(), dir, i.Base)
	}
	if err == nil && result.Tree != "" && result.Tree != state.tree {
		err = errors.New("Returned Git tree differs from the host checkout")
	}
	reason := result.Error
	stateName := "blocked"
	if err != nil {
		reason = err.Error()
	} else if reason != "" && parsed.blocked == "" && (parsed.transient || parsed.missingSession) {
		if parsed.missingSession {
			a.Session = ""
		}
		if i.Attempts < i.Budget {
			stateName = "queued"
			reason = "Agent could not finish. Waiting to retry."
		}
	} else if reason == "" {
		switch {
		case parsed.blocked != "":
			reason = parsed.blocked
		case result.Passed:
			stateName = "complete"
			reason = integratedReason
		case result.Changed && i.Attempts < i.Budget:
			stateName = "queued"
			reason = "Host acceptance failed. Another attempt is scheduled."
		case !result.Changed:
			reason = "The check failed and this attempt made no Git changes. Add a checkpoint before resuming."
		default:
			reason = "Attempt budget exhausted without passing the acceptance check."
		}
	}
	a.Head, a.Tree, a.Diff = state.head, state.tree, state.diff
	a.Status = stateName
	due := int64(0)
	if err == nil && i.Agent == "codex" && result.Quota != nil {
		a.codexHold = &codexHold{RetryAt: result.Quota.RetryAt, Model: i.Profile.Model}
		a.Status, stateName, reason = "quota", "queued", "Waiting for Codex quota. See Codex Usage for queue status."
	} else if stateName == "queued" {
		a.Status = "retry"
		due = time.Now().Add(time.Duration(1<<min(i.Attempts, 6)) * time.Second).Unix()
		tail, _ := readTail(w.s.logPath(a.ID), 2500)
		a.Summary = clip(strings.TrimSpace(a.Summary+"\n\nLatest acceptance output:\n"+tail), 5000)
	}
	integrate := func() error { return integrateTree(r.Context(), path, i.Base, state.tree) }
	var publishing bool
	err = w.s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM host_git_tasks WHERE attempt_id=?)", a.ID).Scan(&publishing)
	if err != nil {
		w.fail(rw, err)
		return
	}
	if publishing && stateName == "complete" {
		integrate = nil
		reason = "Acceptance passed. Publishing the verified attempt branch."
		baseTree, e := gitOutput(r.Context(), dir, "rev-parse", i.Base+"^{tree}")
		if e != nil {
			w.fail(rw, e)
			return
		}
		if strings.TrimSpace(baseTree) == state.tree {
			reason = "Verified, no changes."
			if _, e = w.s.db.Exec("UPDATE host_git_tasks SET state='unchanged' WHERE attempt_id=?", a.ID); e != nil {
				w.fail(rw, e)
				return
			}
		}
	}
	err = w.s.finish(a, stateName, reason, a.Summary, due, integrate)
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.confirmResult(rw, result.Attempt)
}

func (w *Web) confirmResult(rw http.ResponseWriter, attempt int64) {
	var release bool
	err := w.s.db.QueryRow(`SELECT status='complete' AND NOT EXISTS(SELECT 1 FROM host_git_tasks WHERE attempt_id=? AND state NOT IN ('published','unchanged')) FROM attempts WHERE id=?`, attempt, attempt).Scan(&release)
	if err == nil && release {
		rw.Header().Set("Garden-Checkout", "release")
	}
	rw.WriteHeader(204)
}
