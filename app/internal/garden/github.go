package garden

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
)

type githubTask struct {
	ID, Project, Attempt, Intent                     int64
	Operation, Repo, Target, Branch, Base, Tree, SHA string
}
type githubResult struct {
	ID                          int64
	Operation, Key, SHA, Detail string
	Failed                      bool
}

var githubName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)
var gitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func githubRepo(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	for _, p := range []string{"git@github.com:", "ssh://git@github.com/", "https://github.com/"} {
		raw = strings.TrimPrefix(raw, p)
	}
	raw = strings.TrimSuffix(raw, ".git")
	_, name, _ := strings.Cut(raw, "/")
	if !githubName.MatchString(raw) || name == "." || name == ".." {
		return "", errors.New("Enter a GitHub repository as owner/repository or its GitHub URL.")
	}
	return raw, nil
}
func validTarget(name string) bool {
	return name != "" && !strings.HasPrefix(name, "-") && !strings.HasPrefix(name, "garden/") && exec.Command("git", "check-ref-format", "refs/heads/"+name).Run() == nil
}
func (w *Web) projectGithub(rw http.ResponseWriter, r *http.Request, csrf string) {
	var path, repo, target string
	id := idValue(r.PathValue("id"))
	if err := w.s.db.QueryRow("SELECT path,github_repo,target_branch FROM projects WHERE id=?", id).Scan(&path, &repo, &target); err != nil {
		w.fail(rw, err)
		return
	}
	if r.FormValue("action") == "origin" {
		raw, err := gitOutput(r.Context(), path, "remote", "get-url", "origin")
		if err != nil {
			http.Error(rw, "Cannot read origin", 400)
			return
		}
		repo = raw
		branch, err := gitOutput(r.Context(), path, "symbolic-ref", "--short", "HEAD")
		if err != nil {
			http.Error(rw, "Choose the target branch manually", 400)
			return
		}
		target = strings.TrimSpace(branch)
	} else {
		repo = r.FormValue("repo")
		target = strings.TrimSpace(r.FormValue("target"))
	}
	repo, err := githubRepo(repo)
	if err != nil || !validTarget(target) {
		http.Error(rw, "Invalid GitHub repository or target branch", 400)
		return
	}
	_, err = w.s.db.Exec("UPDATE projects SET github_repo=?,target_branch=? WHERE id=?", repo, target, id)
	if err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, fmt.Sprintf("/projects/%d", id), 303)
}
func (s *Store) requestGit(host, project int64, op string) error {
	token, err := hostToken()
	if err != nil {
		return err
	}
	res, err := s.db.Exec(`INSERT INTO host_git_tasks(host_id,project_id,operation,repo,target,state,branch)
 SELECT hp.host_id,p.id,?,p.github_repo,p.target_branch,'queued',? FROM host_projects hp JOIN projects p ON p.id=hp.project_id JOIN hosts h ON h.id=hp.host_id
 WHERE hp.host_id=? AND p.id=? AND h.revoked=0 AND p.github_repo<>''`, op, "garden/access-check-"+token[:24], host, project)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return errors.New("configure the project's GitHub repository first")
	}
	return nil
}
func (s *Store) nextGit(host int64) (*githubTask, error) {
	var t githubTask
	err := s.db.QueryRow(`SELECT g.id,g.project_id,COALESCE(g.attempt_id,0),COALESCE(a.intent_id,0),g.operation,g.repo,g.target,g.branch,COALESCE(i.base,''),COALESCE(a.tree,''),g.sha
 FROM host_git_tasks g JOIN projects p ON p.id=g.project_id JOIN host_projects hp ON hp.project_id=p.id AND hp.host_id=g.host_id
 LEFT JOIN attempts a ON a.id=g.attempt_id LEFT JOIN intents i ON i.id=a.intent_id
 WHERE g.host_id=? AND g.state='queued' AND p.github_repo=g.repo AND p.target_branch=g.target AND (g.attempt_id IS NULL OR a.status='complete') ORDER BY g.id LIMIT 1`, host).Scan(&t.ID, &t.Project, &t.Attempt, &t.Intent, &t.Operation, &t.Repo, &t.Target, &t.Branch, &t.Base, &t.Tree, &t.SHA)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &t, err
}
func (w *Web) gitResult(rw http.ResponseWriter, r *http.Request, host int64) {
	var report githubResult
	if !decodeHost(rw, r, &report, 32<<10) {
		return
	}
	state := "done"
	next := report.Operation
	if report.Failed {
		state = "failed"
	} else if next == "commit" {
		if !gitSHA.MatchString(report.SHA) {
			http.Error(rw, "Invalid commit", 400)
			return
		}
		next = "push"
		state = "queued"
	} else if next == "push" {
		state = "published"
	} else if next == "key" && !strings.HasPrefix(report.Key, "ssh-ed25519 ") {
		http.Error(rw, "Invalid public key", 400)
		return
	}
	tx, err := w.s.db.Begin()
	if err != nil {
		w.fail(rw, err)
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE host_git_tasks SET operation=?,state=?,detail=?,public_key=?,sha=CASE WHEN sha='' THEN ? ELSE sha END
 WHERE id=? AND host_id=? AND operation=? AND state='queued'`, next, state, report.Detail, report.Key, report.SHA, report.ID, host, report.Operation)
	if err != nil {
		w.fail(rw, err)
		return
	}
	changed, err := res.RowsAffected()
	if err == nil && changed == 1 && (report.Operation == "commit" || report.Operation == "push") {
		reason := "Verified, push pending."
		if state == "published" {
			reason = "Verified attempt branch published to GitHub."
		}
		_, err = tx.Exec(`UPDATE intents SET reason=? WHERE status='complete' AND id=(
 SELECT a.intent_id FROM host_git_tasks g JOIN attempts a ON a.id=g.attempt_id WHERE g.id=?)`, reason, report.ID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	if state == "published" {
		if err = w.draftAfterPush(r.Context(), host, report.ID); err != nil {
			_, dbErr := w.s.db.Exec(`UPDATE intents SET status='review-blocked',reason=? WHERE status IN ('complete','review-blocked')
            AND (SELECT MAX(id) FROM attempts WHERE intent_id=intents.id)=(SELECT attempt_id FROM host_git_tasks WHERE id=? AND host_id=? AND state='published')
            AND NOT EXISTS(SELECT 1 FROM github_pull_requests WHERE attempt_id=(SELECT attempt_id FROM host_git_tasks WHERE id=?))`,
				"Draft PR creation needs attention. "+err.Error(), report.ID, host, report.ID)
			if dbErr != nil {
				w.fail(rw, dbErr)
				return
			}
		}
	}
	rw.WriteHeader(204)
}

func (w *Web) draftAfterPush(ctx context.Context, host, task int64) error {
	var intentID, attemptID int64
	err := w.s.db.QueryRow(`SELECT a.intent_id,a.id FROM host_git_tasks g JOIN attempts a ON a.id=g.attempt_id
      WHERE g.id=? AND g.host_id=? AND g.state='published' AND g.operation='push'`, task, host).Scan(&intentID, &attemptID)
	if err != nil {
		return err
	}
	i, err := w.s.intent(intentID)
	if err != nil {
		return err
	}
	attempts, err := w.s.attempts(intentID)
	if err != nil {
		return err
	}
	for _, a := range attempts {
		if a.ID == attemptID && a.canReview() && a.PRNumber == 0 {
			a.prepareReview(ctx, i, w.s.workPath(intentID))
			return w.createDraft(ctx, a, i.Title, a.ReviewBody)
		}
	}
	return nil
}
func (s *Store) planPublication(host int64, j *hostJob) error {
	_, err := s.db.Exec(`INSERT INTO host_git_tasks(host_id,project_id,attempt_id,operation,repo,target,state,branch)
 SELECT ?,id,?,'commit',github_repo,target_branch,'queued',? FROM projects p WHERE p.id=? AND EXISTS
 (SELECT 1 FROM host_git_tasks g WHERE g.project_id=p.id AND g.host_id=? AND g.repo=p.github_repo AND g.operation='key' AND g.state='done')`,
		host, j.Attempt, fmt.Sprintf("garden/intent-%d/attempt-%d", j.Intent, j.Attempt), j.Project, host)
	return err
}

// The reviewer may have access to the repository without access to Garden.
func (a *Attempt) prepareReview(ctx context.Context, intent Intent, worktree string) {
	if a.Status != "complete" || a.PublishState != "published" || a.Diff == "" {
		return
	}
	compare := "https://github.com/" + a.PublishRepo + "/compare/"
	changes, err := gitOutput(ctx, worktree, "diff", "--stat", "--no-ext-diff", "--no-textconv", intent.Base, a.Tree, "--")
	var body strings.Builder
	fmt.Fprintf(&body, "## Purpose and scope\n\n%s\n\n%s\n", intent.Title, strings.TrimSpace(intent.Goal))
	if summary := strings.TrimSpace(a.Summary); summary != "" {
		fmt.Fprintf(&body, "\n## Author’s handoff (before acceptance)\n\n> %s\n", strings.ReplaceAll(summary, "\n", "\n> "))
	}
	fmt.Fprintf(&body, "\n## What to review\n\nReview [the changes from the starting commit to the verified commit](%s%s...%s) against the requested behavior and constraints above. The proposed merge target is `%s`.\n", compare, intent.Base, a.PublishSHA, a.PublishTarget)
	if err == nil && strings.TrimSpace(changes) != "" {
		fmt.Fprintf(&body, "\n    %s\n", strings.ReplaceAll(strings.TrimSpace(changes), "\n", "\n    "))
	}
	fmt.Fprintf(&body, "\n## Verification\n\nGarden independently ran the following command in the repository root during attempt %d. It exited successfully, and the verified tree was published as `%s`. To reproduce the check, run it from that commit.\n\n    %s", a.ID, a.PublishSHA, strings.ReplaceAll(intent.Check, "\n", "\n    "))
	a.ReviewBody = body.String()
}

func (s *Store) githubAccess(ctx context.Context, h int64, p *hostProject) error {
	rows, err := s.db.QueryContext(ctx, `SELECT operation,state,public_key,detail FROM host_git_tasks WHERE host_id=? AND project_id=? AND repo=? AND attempt_id IS NULL AND (operation='key' OR target=?) ORDER BY id`, h, p.ID, p.GithubRepo, p.Target)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var op, state, key, detail string
		if err = rows.Scan(&op, &state, &key, &detail); err != nil {
			return err
		}
		if op == "key" && key != "" {
			p.PublicKey = key
		}
		p.GitStatus = op + " · " + state + " " + detail
	}
	return rows.Err()
}
