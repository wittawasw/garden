package garden

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type githubPR struct {
	NodeID         string `json:"node_id"`
	Mergeable      *bool
	ReviewDecision string `json:"-"`
	Number         int64
	State          string
	Draft, Merged  bool
	Updated        time.Time  `json:"updated_at"`
	MergedAt       *time.Time `json:"merged_at"`
	MergeSHA       string     `json:"merge_commit_sha"`
	Head, Base     struct {
		Ref, SHA string
		Repo     struct {
			Name string `json:"full_name"`
		}
	}
}

func (p githubPR) status() string {
	switch {
	case p.Merged || p.MergedAt != nil:
		return "Merged"
	case p.State == "closed":
		return "Closed without merge"
	case p.ReviewDecision == "CHANGES_REQUESTED":
		return "Changes requested"
	case p.Mergeable != nil && !*p.Mergeable:
		return "Merge conflict"
	case p.Draft:
		return "Draft"
	default:
		return "Open"
	}
}
func (s *Store) savePR(attempt int64, repo string, p githubPR) error {
	if p.Number <= 0 || p.Updated.IsZero() || (p.State != "open" && p.State != "closed") {
		return errors.New("GitHub returned an invalid pull request")
	}
	var mergedAt int64
	if p.MergedAt != nil {
		mergedAt = p.MergedAt.Unix()
	}
	sha := ""
	state := p.status()
	if state == "Merged" {
		sha = p.MergeSHA
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`INSERT INTO github_pull_requests(attempt_id,repository,number,state,updated_at_github,merge_sha,merged_at)
 VALUES(?,?,?,?,?,?,?) ON CONFLICT(attempt_id) DO UPDATE SET state=excluded.state,updated_at_github=excluded.updated_at_github,
 merge_sha=excluded.merge_sha,merged_at=excluded.merged_at
 WHERE github_pull_requests.repository=excluded.repository AND github_pull_requests.number=excluded.number
 AND github_pull_requests.state<>'Merged'
 AND (excluded.state='Merged' OR excluded.updated_at_github>=github_pull_requests.updated_at_github)`,
		attempt, strings.ToLower(repo), p.Number, state, p.Updated.Unix(), sha, mergedAt)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed > 0 {
		status := "complete"
		switch state {
		case "Merged":
			status = "done"
		case "Changes requested", "Merge conflict", "Closed without merge":
			status = "review-blocked"
		}
		_, err = tx.Exec(`UPDATE intents SET status=?,reason=? WHERE status IN ('complete','review-blocked')
          AND id=(SELECT intent_id FROM attempts WHERE id=?)
          AND ?=(SELECT MAX(id) FROM attempts WHERE intent_id=intents.id)`, status, fmt.Sprintf("PR #%d · %s", p.Number, state), attempt, attempt)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (a Attempt) canReview() bool {
	return a.Status == "complete" && a.PublishState == "published" && a.Diff != ""
}

func (w *Web) updatePullRequest(r *http.Request, a *Attempt) error {
	switch r.PostForm.Get("action") {
	case "create":
		a.ReviewTitle = r.PostForm.Get("title")
		a.ReviewBody = r.PostForm.Get("body")
		return w.createDraft(r.Context(), *a, a.ReviewTitle, a.ReviewBody)
	case "ready", "merge":
		return w.changePR(r.Context(), *a, r.PostForm.Get("action"))
	case "check":
		return w.checkPR(r.Context(), *a)
	default:
		return errors.New("Invalid pull request action.")
	}
}

func (w *Web) redirectPullRequest(rw http.ResponseWriter, r *http.Request, _ string) {
	var intentID int64
	if err := w.s.db.QueryRow("SELECT intent_id FROM attempts WHERE id=?", idValue(r.PathValue("id"))).Scan(&intentID); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, fmt.Sprintf("/intents/%d#pull-request-%d", intentID, idValue(r.PathValue("id"))), http.StatusSeeOther)
}

func (w *Web) createDraft(ctx context.Context, a Attempt, title, body string) error {
	if strings.TrimSpace(title) == "" || len(title) > 256 || len(body) > 65536 {
		return errors.New("Enter a title of up to 256 bytes and a description of up to 65536 bytes.")
	}
	w.githubCreate.Lock()
	defer w.githubCreate.Unlock()
	var linked bool
	if err := w.s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM github_pull_requests WHERE attempt_id=?)", a.ID).Scan(&linked); err != nil || linked {
		return err
	}
	token, err := w.github.token(ctx)
	if err != nil {
		return err
	}
	path := "/repos/" + a.PublishRepo + "/pulls"
	owner, _, _ := strings.Cut(a.PublishRepo, "/")
	query := url.Values{"state": {"all"}, "base": {a.PublishTarget}, "head": {owner + ":" + a.PublishBranch}}
	var existing []githubPR
	if err = w.github.request(ctx, http.MethodGet, path+"?"+query.Encode(), token, nil, &existing); err != nil {
		return err
	}
	if len(existing) > 0 {
		return w.s.savePR(a.ID, a.PublishRepo, existing[0])
	}
	input := map[string]any{"title": title, "body": body, "head": a.PublishBranch, "base": a.PublishTarget, "draft": true}
	var pr githubPR
	if err = w.github.request(ctx, http.MethodPost, path, token, input, &pr); err != nil {
		return err
	}
	return w.s.savePR(a.ID, a.PublishRepo, pr)
}

func (w *Web) checkPR(ctx context.Context, a Attempt) error {
	if a.PRNumber == 0 {
		return errors.New("Create a draft pull request first.")
	}
	token, err := w.github.token(ctx)
	if err != nil {
		return err
	}
	var pr githubPR
	path := fmt.Sprintf("/repos/%s/pulls/%d", a.PublishRepo, a.PRNumber)
	if err = w.github.request(ctx, http.MethodGet, path, token, nil, &pr); err != nil {
		return err
	}
	if pr.Number != a.PRNumber {
		return errors.New("GitHub returned another pull request")
	}
	if err = w.github.reviewDecision(ctx, token, &pr); err != nil {
		return err
	}
	return w.s.savePR(a.ID, a.PublishRepo, pr)
}

func (w *Web) changePR(ctx context.Context, a Attempt, action string) error {
	if a.PRNumber == 0 {
		return errors.New("No linked pull request.")
	}
	token, err := w.github.token(ctx)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("/repos/%s/pulls/%d", a.PublishRepo, a.PRNumber)
	var pr githubPR
	if err = w.github.request(ctx, "GET", path, token, nil, &pr); err != nil {
		return err
	}
	if pr.Number != a.PRNumber || !equalRepo(pr.Base.Repo.Name, a.PublishRepo) || pr.Base.Ref != a.PublishTarget || !equalRepo(pr.Head.Repo.Name, a.PublishRepo) || pr.Head.Ref != a.PublishBranch || !gitSHA.MatchString(a.PublishSHA) || pr.Head.SHA != a.PublishSHA {
		return errors.New("Pull request branches or commit no longer match this verified attempt.")
	}
	if pr.State == "closed" {
		return w.s.savePR(a.ID, a.PublishRepo, pr)
	}
	switch action {
	case "ready":
		if pr.Draft {
			var result struct {
				Data struct {
					MarkPullRequestReadyForReview struct {
						PullRequest struct {
							IsDraft bool
							ID      string
						}
					}
				}
				Errors []struct{ Message string }
			}
			input := map[string]any{"query": "mutation($id:ID!){markPullRequestReadyForReview(input:{pullRequestId:$id}){pullRequest{id isDraft}}}", "variables": map[string]string{"id": pr.NodeID}}
			if err = w.github.request(ctx, "POST", "/graphql", token, input, &result); err != nil {
				return err
			}
			if len(result.Errors) > 0 {
				return errors.New(result.Errors[0].Message)
			}
			updated := result.Data.MarkPullRequestReadyForReview.PullRequest
			if pr.NodeID == "" || updated.ID != pr.NodeID || updated.IsDraft {
				return errors.New("GitHub did not mark the PR ready for review.")
			}
		}
	case "merge":
		if pr.Draft {
			return errors.New("Mark the draft ready for review before merging.")
		}
		if err = w.github.reviewDecision(ctx, token, &pr); err != nil {
			return err
		}
		if pr.status() != "Open" {
			if err = w.s.savePR(a.ID, a.PublishRepo, pr); err != nil {
				return err
			}
			return fmt.Errorf("Cannot merge: %s", pr.status())
		}
		var result struct {
			Merged  bool
			Message string
		}
		if err = w.github.request(ctx, "PUT", path+"/merge", token, map[string]string{"sha": a.PublishSHA}, &result); err != nil {
			return err
		}
		if !result.Merged {
			return fmt.Errorf("GitHub did not merge the PR: %s", result.Message)
		}
	}
	return w.checkPR(ctx, a)
}

func (api githubApp) reviewDecision(ctx context.Context, token string, pr *githubPR) error {
	if pr.State != "open" || pr.NodeID == "" {
		return nil
	}
	var result struct {
		Data struct {
			Node *struct{ ReviewDecision string }
		}
		Errors []struct{ Message string }
	}
	input := map[string]any{"query": "query($id:ID!){node(id:$id){... on PullRequest{reviewDecision}}}", "variables": map[string]string{"id": pr.NodeID}}
	if err := api.request(ctx, "POST", "/graphql", token, input, &result); err != nil {
		return err
	}
	if len(result.Errors) > 0 {
		return errors.New(result.Errors[0].Message)
	}
	if result.Data.Node == nil {
		return errors.New("GitHub returned no review status.")
	}
	pr.ReviewDecision = result.Data.Node.ReviewDecision
	return nil
}

func (w *Web) githubWebhook(rw http.ResponseWriter, r *http.Request) {
	if w.github.webhookSecret == "" {
		http.NotFound(rw, r)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, 2<<20))
	if err != nil {
		http.Error(rw, "Invalid webhook body", 400)
		return
	}
	mac := hmac.New(sha256.New, []byte(w.github.webhookSecret))
	mac.Write(raw)
	if !hmac.Equal([]byte("sha256="+hex.EncodeToString(mac.Sum(nil))), []byte(r.Header.Get("X-Hub-Signature-256"))) {
		http.Error(rw, "Invalid webhook signature", http.StatusUnauthorized)
		return
	}
	kind := r.Header.Get("X-GitHub-Event")
	if kind != "pull_request" && kind != "pull_request_review" {
		rw.WriteHeader(204)
		return
	}
	var event struct {
		Action string
		PR     githubPR `json:"pull_request"`
		Repo   struct {
			Name string `json:"full_name"`
		} `json:"repository"`
	}
	if err = json.Unmarshal(raw, &event); err != nil {
		http.Error(rw, "Invalid pull request event", 400)
		return
	}
	switch event.Action {
	case "closed", "opened", "reopened", "converted_to_draft", "ready_for_review", "synchronize", "submitted", "dismissed":
	default:
		rw.WriteHeader(204)
		return
	}
	var attempt int64
	err = w.s.db.QueryRow("SELECT attempt_id FROM github_pull_requests WHERE repository=? AND number=?", strings.ToLower(event.Repo.Name), event.PR.Number).Scan(&attempt)
	// A webhook can arrive before the create response links the PR.
	if errors.Is(err, sql.ErrNoRows) && equalRepo(event.Repo.Name, event.PR.Head.Repo.Name) && equalRepo(event.Repo.Name, event.PR.Base.Repo.Name) {
		err = w.s.db.QueryRow(`SELECT g.attempt_id FROM host_git_tasks g JOIN attempts a ON a.id=g.attempt_id
      WHERE lower(g.repo)=lower(?) AND g.branch=? AND g.target=? AND g.sha=? AND g.state='published' AND a.status='complete'
      AND NOT EXISTS (SELECT 1 FROM github_pull_requests WHERE attempt_id=g.attempt_id)`,
			event.Repo.Name, event.PR.Head.Ref, event.PR.Base.Ref, event.PR.Head.SHA).Scan(&attempt)
	}

	if errors.Is(err, sql.ErrNoRows) {
		rw.WriteHeader(204)
		return
	}
	if err == nil {
		if event.PR.State == "open" && event.PR.NodeID != "" {
			err = w.checkPR(r.Context(), Attempt{ID: attempt, PublishRepo: event.Repo.Name, PRNumber: event.PR.Number})
		} else {
			err = w.s.savePR(attempt, event.Repo.Name, event.PR)
		}
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	rw.WriteHeader(204)
}

func equalRepo(a, b string) bool { return a != "" && strings.EqualFold(a, b) }
