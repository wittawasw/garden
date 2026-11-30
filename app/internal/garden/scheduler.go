package garden

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type Scheduler struct {
	store           *Store
	codex, openCode string
	wake            chan struct{}
}

func NewScheduler(store *Store, codex, openCode string) (*Scheduler, error) {
	if err := store.recoverRuns(); err != nil {
		return nil, err
	}
	return &Scheduler{store: store, codex: codex, openCode: openCode, wake: make(chan struct{}, 1)}, nil
}

func (s *Scheduler) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Scheduler) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		intent, project, attempt, err := s.store.claim()
		if err == nil {
			if err = s.execute(ctx, intent, project, attempt); err != nil {
				log.Printf("finish Garden attempt %d: %v", attempt.ID, err)
				// Preserve the claim and stop dispatching until recovery can reconcile it.
				if recoverErr := s.store.recoverRuns(); recoverErr != nil {
					log.Printf("recover Garden scheduler: %v", recoverErr)
				}
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("claim Garden intent: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-tick.C:
		}
	}
}

func (s *Scheduler) binary(agent string) string {
	if agent == "opencode" {
		return s.openCode
	}
	return s.codex
}

func (s *Scheduler) command(i Intent, session string, standalone bool) ([]string, io.Reader) {
	prompt := fmt.Sprintf("Garden intent: %s\nDesired outcome and constraints:\n%s\nOwner's acceptance command:\n%s\nMost recent checkpoint or owner instructions:\n%s\n\nMake a focused step toward the outcome in this worktree. Preserve existing changes. Do not commit, push, deploy, or work outside this worktree. Garden will run the acceptance check independently. End with a brief checkpoint describing what changed and what remains. If an owner decision or missing input prevents progress, end with a line beginning GARDEN_BLOCKED: and explain what you need.", i.Title, i.Goal, i.Check, i.Checkpoint)
	prompt = i.Profile.instructions(i.Agent, s.store) + prompt
	if i.Agent == "opencode" {
		args := []string{"run"}
		if standalone {
			args = append(args, "--standalone")
		}
		args = append(args, "--format", "json")
		if i.Profile.Model != "" {
			args = append(args, "--model", i.Profile.Model)
		}
		if session != "" {
			args = append(args, "--session", session)
		}
		if i.Image != "" {
			args = append(args, "--file", s.store.imagePath(i.Image))
		}
		return append(args, "--", prompt), nil
	}
	args := []string{"--ask-for-approval", "never", "exec", "--json", "--sandbox", "workspace-write"}
	if session != "" {
		args = append(args, "resume")
	}
	if i.Profile.Model != "" {
		args = append(args, "--model", i.Profile.Model)
	}
	if i.Image != "" {
		args = append(args, "--image", s.store.imagePath(i.Image))
	}
	args = append(args, "--")
	if session != "" {
		args = append(args, session)
	}
	return append(args, "-"), strings.NewReader(prompt)
}

var errProcessAlive = errors.New("Garden could not confirm the process group stopped")

func processAlive(group int) bool {
	if group <= 0 {
		return false
	}
	err := syscall.Kill(-group, 0)
	return !errors.Is(err, syscall.ESRCH)
}

func stopGroup(group int) error {
	err := syscall.Kill(-group, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return stopGroup(cmd.Process.Pid) }
	cmd.WaitDelay = 2 * time.Second
}

func (s *Scheduler) process(ctx context.Context, id int64, dir string, file *os.File, input io.Reader, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, input, file, file
	cmd.Env = runtimeEnvironment(cmd.Environ(), env)
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	group := cmd.Process.Pid
	if _, err := s.store.db.Exec("UPDATE attempts SET pgid=? WHERE id=?", group, id); err != nil {
		_ = stopGroup(group)
		_ = cmd.Wait()
		// The launch was not durably recorded. Keep recovery manual.
		return errors.Join(errProcessAlive, err)
	}
	err := cmd.Wait()
	if processAlive(group) {
		_ = stopGroup(group)
		until := time.Now().Add(2 * time.Second)
		for processAlive(group) && time.Now().Before(until) {
			time.Sleep(25 * time.Millisecond)
		}
		if processAlive(group) {
			return errProcessAlive
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (s *Scheduler) execute(parent context.Context, i Intent, p Project, a Attempt) error {
	ctx, cancel := context.WithTimeout(parent, 20*time.Minute)
	defer cancel()
	monitorDone := make(chan struct{})
	defer close(monitorDone)
	go func() {
		tick := time.NewTicker(300 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-monitorDone:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				var status string
				if s.store.db.QueryRow("SELECT status FROM intents WHERE id=?", i.ID).Scan(&status) == nil && status != "running" {
					cancel()
					return
				}
			}
		}
	}()
	finish := func(state, reason string) error {
		a.Status = state
		if state == "queued" {
			a.Status = "retry"
			if a.codexHold != nil {
				a.Status = "quota"
			}
		}
		due := int64(0)
		if state == "queued" && a.codexHold == nil {
			due = time.Now().Add(time.Duration(1<<min(i.Attempts, 6)) * time.Second).Unix()
		} else if state == "queued" {
			due = time.Now().Unix()
		}
		return s.store.finish(a, state, reason, a.Summary, due, nil)
	}
	finishError := func(err error) error {
		switch {
		case errors.Is(err, errProcessAlive):
			return finish("interrupted", err.Error())
		case parent.Err() != nil:
			return finish("paused", "Garden shut down. Resume to continue from the saved worktree.")
		case errors.Is(err, context.DeadlineExceeded):
			return finish("blocked", "The attempt exceeded its 20-minute limit.")
		case errors.Is(err, context.Canceled):
			return finish("paused", "Attempt stopped.")
		default:
			return finish("blocked", err.Error())
		}
	}
	file, err := os.OpenFile(s.store.logPath(a.ID), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return finishError(err)
	}
	defer file.Close()
	note := func(message string) { fmt.Fprintln(file, "\n[Garden] "+message) }
	launch := runtimeLaunch{binary: s.binary(i.Agent), standalone: true, close: func() {}}
	var runtime agentRuntime
	if i.Profile.ID != 0 {
		var err error
		runtime, err = s.store.runtime(i.Agent)
		if errors.Is(err, sql.ErrNoRows) {
			return finishError(errors.New("The agent's runtime is no longer registered."))
		}
		if err != nil {
			return finishError(err)
		}
		launch, err = s.store.launch(ctx, runtime, p, i.Profile.Model, i.Profile.Pinned...)
		if err != nil {
			return finishError(err)
		}
	}
	defer launch.close()
	if i.Profile.ID == 0 {
		launch.env, err = s.store.runtimeVariables(p, i.Agent)
		if err != nil {
			return finishError(err)
		}
	}
	chatGPT := i.Agent == "codex" && runtime.AuthMode == "chatgpt"
	const quotaReason = "Waiting for Codex quota. See Codex Usage for queue status."
	if i.Agent == "codex" {
		hold, err := s.store.codexQuotaHold()
		if err != nil {
			return finishError(err)
		}
		model := i.Profile.Model
		if hold != nil {
			model = hold.Model
		}
		if chatGPT {
			quota, err := readCodexQuota(ctx, launch)
			if ctx.Err() != nil {
				return finishError(ctx.Err())
			}
			var observed bool
			if err == nil {
				now := time.Now()
				a.codexHold, observed = quota.hold(now, model)
				if observed && a.codexHold == nil && model != i.Profile.Model {
					model = i.Profile.Model
					a.codexHold, _ = quota.hold(now, model)
				}
				if a.codexHold != nil {
					a.codexHold.Model = model
				}
			}
			if !observed && hold != nil {
				hold.RetryAt = time.Now().Add(codexQuotaRecheck).Unix()
				a.codexHold = hold
			}
		} else if hold != nil {
			a.codexHold = &codexHold{Model: hold.Model}
		}
		if a.codexHold != nil {
			note(quotaReason)
			return finish("queued", quotaReason)
		}
		if hold != nil {
			if _, err := s.store.db.Exec("DELETE FROM codex_quota_holds WHERE runtime='codex'"); err != nil {
				return finishError(err)
			}
		}
	}
	dir := s.store.workPath(i.ID)
	if _, err = os.Stat(filepath.Join(dir, ".git")); errors.Is(err, os.ErrNotExist) {
		note("Preparing isolated Git worktree")
		err = s.process(ctx, a.ID, p.Path, file, nil, nil, "git", "worktree", "add", "--detach", dir, "HEAD")
	}
	if err != nil {
		return finishError(fmt.Errorf("prepare worktree: %w", err))
	}
	before, err := snapshot(ctx, dir, "")
	if err != nil {
		return finishError(fmt.Errorf("read starting Git state: %w", err))
	}
	if i.Base == "" {
		i.Base = before.head
		if _, err := s.store.db.Exec("UPDATE intents SET base=? WHERE id=?", i.Base, i.ID); err != nil {
			return finishError(fmt.Errorf("save worktree base: %w", err))
		}
	}
	if err = s.store.installRunSkills(i.Agent, i.Profile.Pinned); err != nil {
		return finishError(err)
	}
	args, input := s.command(i, a.Session, launch.standalone)
	note("Running " + i.AgentLabel())
	runErr := s.process(ctx, a.ID, dir, file, input, launch.env, launch.binary, append(launch.options, args...)...)
	result := readAgentLog(s.store.logPath(a.ID))
	if result.session != "" {
		a.Session = result.session
	}
	a.Summary = result.summary
	if runErr == nil && result.failed {
		runErr = errors.New("agent reported a failed turn")
	}
	if i.Agent == "codex" {
		a.codexUsage = result.usage
		if runErr != nil && result.quota {
			if chatGPT {
				quota, err := readCodexQuota(ctx, launch)
				if err == nil {
					a.codexHold, _ = quota.hold(time.Now(), i.Profile.Model)
				}
			}
			if a.codexHold == nil {
				a.codexHold = &codexHold{}
			}
			a.codexHold.Model = i.Profile.Model
		}
	}
	if errors.Is(runErr, errProcessAlive) {
		return finishError(runErr)
	}

	// A stop request preserves the worktree and captures its final change when possible.
	captureCtx, cancelCapture := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancelCapture()
	changes, err := snapshot(captureCtx, dir, i.Base)
	if err == nil {
		a.Head, a.Tree, a.Diff = changes.head, changes.tree, changes.diff
	}
	if ctx.Err() != nil {
		return finishError(ctx.Err())
	}
	if err != nil {
		return finishError(fmt.Errorf("record Git changes: %w", err))
	}
	if a.codexHold != nil {
		note(quotaReason)
		return finish("queued", quotaReason)
	}
	if runErr != nil {
		note(runErr.Error())
		if result.missingSession {
			a.Session = ""
		}
		if i.Attempts < i.Budget && (result.transient || result.missingSession) {
			return finish("queued", "Agent could not finish. Waiting to retry.")
		}
		return finishError(fmt.Errorf("agent failed: %w. See the attempt output", runErr))
	}

	note("Running acceptance check: " + i.Check)
	checkErr := s.process(ctx, a.ID, dir, file, nil, nil, "/bin/sh", "-c", i.Check)
	if checkErr != nil {
		note("Acceptance check failed: " + checkErr.Error())
	}
	if errors.Is(checkErr, errProcessAlive) || ctx.Err() != nil {
		if ctx.Err() != nil && !errors.Is(checkErr, errProcessAlive) {
			checkErr = ctx.Err()
		}
		return finishError(checkErr)
	}
	after, err := snapshot(ctx, dir, i.Base)
	if err != nil {
		return finishError(fmt.Errorf("record checked Git state: %w", err))
	}
	a.Head, a.Tree, a.Diff = after.head, after.tree, after.diff
	if after.head != changes.head || after.tree != changes.tree {
		return finish("blocked", "The acceptance check changed the Git state. Use a check that leaves source files unchanged.")
	}
	if result.blocked != "" {
		return finish("blocked", result.blocked)
	}
	if checkErr == nil {
		note("Acceptance check passed; applying verified changes to the project checkout")
		a.Status = "complete"
		return s.store.finish(a, "complete", integratedReason, a.Summary, 0, func() error {
			err := integrateTree(ctx, p.Path, i.Base, after.tree)
			if err != nil {
				note(integrationBlockedReason(err))
			}
			return err
		})
	}
	if changes.head == before.head && changes.tree == before.tree {
		return finish("blocked", "The check failed and this attempt made no Git changes. Add a checkpoint before resuming.")
	}
	if i.Attempts >= i.Budget {
		return finish("blocked", "Attempt budget exhausted without passing the acceptance check.")
	}
	feedback := a.Summary
	if tail, e := readTail(s.store.logPath(a.ID), 2500); e == nil {
		feedback = strings.TrimSpace(feedback + "\n\nLatest acceptance output:\n" + tail)
	}
	a.Summary = clip(feedback, 5000)
	return finish("queued", "Acceptance check failed. Another attempt is scheduled.")
}

type gitState struct{ head, tree, diff string }

func snapshot(ctx context.Context, dir, base string) (gitState, error) {
	head, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return gitState{}, err
	}
	tmp, err := os.MkdirTemp("", "garden-index-")
	if err != nil {
		return gitState{}, err
	}
	defer os.RemoveAll(tmp)
	git := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(tmp, "index"))
		return cmd
	}
	if out, err := git("read-tree", "HEAD").CombinedOutput(); err != nil {
		return gitState{}, fmt.Errorf("%w: %s", err, out)
	}
	if out, err := git("add", "-A", "--", ".").CombinedOutput(); err != nil {
		return gitState{}, fmt.Errorf("%w: %s", err, out)
	}
	tree, err := git("write-tree").Output()
	if err != nil {
		return gitState{}, err
	}
	state := gitState{head: strings.TrimSpace(string(head)), tree: strings.TrimSpace(string(tree))}
	if base != "" {
		ref := "refs/garden/snapshots/" + state.tree
		if out, err := git("update-ref", ref, state.tree).CombinedOutput(); err != nil {
			return gitState{}, fmt.Errorf("retain Git snapshot: %w: %s", err, out)
		}
		var diff cappedBuffer
		cmd := git("--no-pager", "diff", "--cached", "--no-ext-diff", "--no-textconv", base, "--")
		cmd.Stdout = &diff
		if err := cmd.Run(); err != nil {
			return gitState{}, err
		}
		state.diff = diff.String()
	}
	return state, nil
}

type cappedBuffer struct {
	data    bytes.Buffer
	clipped bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := min(len(p), max(0, 96*1024-b.data.Len()))
	_, _ = b.data.Write(p[:n])
	b.clipped = b.clipped || n < len(p)
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	text := strings.ToValidUTF8(b.data.String(), "")
	if b.clipped {
		return text + "\n[Diff preview truncated]"
	}
	return text
}

type agentResult struct {
	session, summary, blocked                string
	failed, transient, missingSession, quota bool
	usage                                    *codexTokens
}

func readAgentLog(path string) agentResult {
	file, err := os.Open(path)
	if err != nil {
		return agentResult{}
	}
	defer file.Close()
	var result agentResult
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 4096), 4*1024*1024)
	for lines.Scan() {
		var event struct {
			Type    string
			Session string `json:"sessionID"`
			Thread  string `json:"thread_id"`
			Item    struct{ Type, Text string }
			Part    struct{ Text string }
			Usage   *codexTokens
			Message string
			Error   json.RawMessage
		}
		line := lines.Bytes()
		if json.Unmarshal(line, &event) == nil {
			if event.Session != "" {
				result.session = event.Session
			}
			if event.Thread != "" {
				result.session = event.Thread
			}
			switch {
			case event.Type == "item.completed" && event.Item.Type == "agent_message":
				result.summary = clip(event.Item.Text, 4000)
			case event.Type == "text":
				result.summary = clip(event.Part.Text, 4000)
			case event.Type == "turn.failed" || event.Type == "error":
				result.failed = true
				result.quota = result.quota || codexQuotaError(event.Message) || codexQuotaError(string(event.Error))
			case event.Type == "turn.completed" && event.Usage != nil:
				if result.usage == nil {
					result.usage = &codexTokens{}
				}
				result.usage.Input += event.Usage.Input
				result.usage.Output += event.Usage.Output
			}
		}
		lower := strings.ToLower(string(line))
		if event.Type == "" && !json.Valid(line) {
			result.quota = result.quota || codexQuotaError(lower)
		}
		if event.Type == "turn.failed" || event.Type == "error" || event.Type == "" {
			result.transient = result.transient || strings.Contains(lower, "rate limit") || strings.Contains(lower, "connection reset") || strings.Contains(lower, "temporarily unavailable")
			result.missingSession = result.missingSession || strings.Contains(lower, "session not found") || strings.Contains(lower, "no rollout found")
		}
	}
	for _, line := range strings.Split(result.summary, "\n") {
		if reason, ok := strings.CutPrefix(strings.TrimSpace(line), "GARDEN_BLOCKED:"); ok {
			result.blocked = strings.TrimSpace(reason)
		}
	}
	return result
}

func readTail(path string, limit int64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if _, err = file.Seek(max(0, info.Size()-limit), io.SeekStart); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(file, limit))
	return strings.ToValidUTF8(string(data), ""), err
}
