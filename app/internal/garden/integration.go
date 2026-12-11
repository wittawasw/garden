package garden

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const integratedReason = "Acceptance check passed and verified changes were applied to the project checkout."

// Apply the full verified tree delta without modifying the project's index.
func integrateTree(ctx context.Context, project, base, tree string) error {
	git := func(args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "git", append([]string{"-C", project}, args...)...)
	}
	root, err := git("rev-parse", "--show-toplevel").Output()
	if err != nil {
		return errors.New("the registered project is no longer a Git checkout")
	}
	projectInfo, projectErr := os.Stat(project)
	rootInfo, rootErr := os.Stat(strings.TrimSuffix(string(root), "\n"))
	if projectErr != nil || rootErr != nil || !os.SameFile(projectInfo, rootInfo) {
		return errors.New("the registered project is no longer a Git checkout")
	}
	if err := git("merge-base", "--is-ancestor", base, "HEAD").Run(); err != nil {
		return errors.New("the project checkout does not descend from the intent's starting commit")
	}

	patchDir, err := os.MkdirTemp("", "garden-integration-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(patchDir)
	patch := filepath.Join(patchDir, "verified.patch")
	out, err := git("diff", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv",
		"--no-color", "--src-prefix=a/", "--dst-prefix=b/", "--output="+patch, base, tree, "--").CombinedOutput()
	if err != nil {
		return fmt.Errorf("generate verified patch: %w: %s", err, out)
	}
	info, err := os.Stat(patch)
	if err != nil || info.Size() == 0 {
		return err
	}

	out, err = git("-c", "apply.ignoreWhitespace=no", "apply", "--whitespace=nowarn", "--", patch).CombinedOutput()
	if err == nil {
		return nil
	}
	// A previous attempt or a manual merge may already have applied the delta.
	if git("-c", "apply.ignoreWhitespace=no", "apply", "--check", "--reverse", "--whitespace=nowarn", "--", patch).Run() == nil {
		return nil
	}
	return fmt.Errorf("could not apply the verified changes: %s", strings.TrimSpace(string(out)))
}

func integrationBlockedReason(err error) string {
	return "Acceptance check passed. Integration is blocked: " + clip(err.Error(), 3000)
}

func (s *Store) retryIntegration(parent context.Context, id int64) error {
	tx, err := s.db.BeginTx(parent, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var project, base, tree string
	var attemptID int64
	err = tx.QueryRow(`SELECT p.path, i.base, a.tree, a.id
 FROM intents i JOIN projects p ON p.id=i.project_id
 JOIN attempts a ON a.id=(SELECT MAX(id) FROM attempts WHERE intent_id=i.id)
 WHERE i.id=? AND i.status='blocked' AND a.status='integration-blocked'`, id).Scan(&project, &base, &tree, &attemptID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	if err := integrateTree(ctx, project, base, tree); err != nil {
		if _, err := tx.Exec("UPDATE intents SET reason=? WHERE id=?", integrationBlockedReason(err), id); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec("UPDATE attempts SET status='complete' WHERE id=?", attemptID); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE intents SET status='complete',reason=? WHERE id=?", integratedReason, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
