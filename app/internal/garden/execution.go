package garden

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func agentCommand(store *Store, i Intent, session string, standalone bool) ([]string, io.Reader) {
	prompt := fmt.Sprintf("Garden intent: %s\nDesired outcome and constraints:\n%s\nOwner's acceptance command:\n%s\nMost recent checkpoint or owner instructions:\n%s\n\nMake a focused step toward the outcome in this worktree. Preserve existing changes. Do not commit, push, deploy, or work outside this worktree. Garden will run the acceptance check independently. End with a brief checkpoint describing what changed and what remains. If an owner decision or missing input prevents progress, end with a line beginning GARDEN_BLOCKED: and explain what you need.", i.Title, i.Goal, i.Check, i.Checkpoint)
	prompt = i.Profile.instructions(i.Agent, store) + prompt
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
			args = append(args, "--file", store.imagePath(i.Image))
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
		args = append(args, "--image", store.imagePath(i.Image))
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
