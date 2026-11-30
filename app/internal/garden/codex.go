package garden

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type codexRPC struct {
	cmd   *exec.Cmd
	input io.WriteCloser
	out   *bufio.Scanner
	next  int
}

type codexMessage struct {
	ID                    json.RawMessage
	Method                string
	Params, Result, Error json.RawMessage
}

func openCodexRPC(ctx context.Context, launch runtimeLaunch) (*codexRPC, error) {
	cmd := launch.command(ctx, "app-server")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return nil, errors.New("Could not start the Codex app server.")
	}
	rpc := &codexRPC{cmd: cmd, input: in, out: bufio.NewScanner(out)}
	rpc.out.Buffer(make([]byte, 8192), 2<<20)
	client := map[string]string{"name": "garden", "title": "Garden", "version": "1"}
	if err = rpc.call("initialize", map[string]any{"clientInfo": client}, nil); err == nil {
		err = json.NewEncoder(in).Encode(map[string]string{"method": "initialized"})
	}
	if err != nil {
		rpc.close()
		return nil, errors.New("Could not initialize the Codex app server.")
	}
	return rpc, nil
}

func (r *codexRPC) close() {
	_ = r.input.Close()
	_ = stopGroup(r.cmd.Process.Pid)
	_ = r.cmd.Wait()
}

func (r *codexRPC) message() (codexMessage, error) {
	for r.out.Scan() {
		var msg codexMessage
		if json.Unmarshal(r.out.Bytes(), &msg) == nil {
			return msg, nil
		}
	}
	return codexMessage{}, errors.New("The Codex app server stopped responding.")
}

func (r *codexRPC) call(method string, params any, result any) error {
	r.next++
	request := map[string]any{"id": r.next, "method": method, "params": params}
	if err := json.NewEncoder(r.input).Encode(request); err != nil {
		return err
	}
	for {
		msg, err := r.message()
		if err != nil {
			return err
		}
		var id int
		if json.Unmarshal(msg.ID, &id) != nil || id != r.next {
			continue
		}
		if len(msg.Error) != 0 && string(msg.Error) != "null" {
			return errors.New("Codex rejected the request.")
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(msg.Result, result)
	}
}

func codexModels(ctx context.Context, launch runtimeLaunch) ([]string, error) {
	rpc, err := openCodexRPC(ctx, launch)
	if err != nil {
		return nil, err
	}
	defer rpc.close()
	var models []string
	cursor := ""
	for {
		var page struct {
			Data       []struct{ Model string }
			NextCursor string
		}
		params := map[string]any{"limit": 100, "includeHidden": false}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := rpc.call("model/list", params, &page); err != nil {
			return nil, errors.New("Could not list Codex models. Check the runtime's authentication and CLI version.")
		}
		for _, item := range page.Data {
			if modelID.MatchString(item.Model) {
				models = append(models, item.Model)
			}
		}
		if page.NextCursor == "" {
			return models, nil
		}
		if page.NextCursor == cursor {
			return nil, errors.New("Codex returned an invalid model list cursor.")
		}
		cursor = page.NextCursor
	}
}

type codexLogin struct {
	mu      sync.Mutex
	attempt *codexLoginAttempt
}

type codexLoginAttempt struct {
	URL, Code, Status string
	Pending           bool
	cancel            context.CancelFunc
	done              chan struct{}
}

func (l *codexLogin) status() codexLoginAttempt {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.attempt == nil {
		return codexLoginAttempt{}
	}
	return codexLoginAttempt{URL: l.attempt.URL, Code: l.attempt.Code, Status: l.attempt.Status, Pending: l.attempt.Pending}
}

func (l *codexLogin) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.attempt != nil {
		l.attempt.cancel()
	}
}

func (l *codexLogin) start(launch runtimeLaunch, flow string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	previous := l.attempt
	if previous != nil {
		previous.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	attempt := &codexLoginAttempt{Status: "Starting ChatGPT sign-in…", Pending: true, cancel: cancel, done: make(chan struct{})}
	l.attempt = attempt
	go func() {
		defer cancel()
		defer close(attempt.done)
		if previous != nil {
			<-previous.done
		}
		l.signIn(ctx, launch, flow, attempt)
	}()
}

func (l *codexLogin) signIn(ctx context.Context, launch runtimeLaunch, flow string, attempt *codexLoginAttempt) {
	update := func(status, signInURL, code string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		attempt.Status, attempt.URL, attempt.Code = status, signInURL, code
		attempt.Pending = signInURL != ""
	}
	rpc, err := openCodexRPC(ctx, launch)
	if err != nil {
		update("Could not start ChatGPT sign-in. Check the Codex CLI installation.", "", "")
		return
	}
	defer rpc.close()
	var result struct {
		LoginID, AuthURL, VerificationURL, UserCode string
	}
	if err := rpc.call("account/login/start", map[string]string{"type": flow}, &result); err != nil {
		update("Could not start ChatGPT sign-in. For device codes, check your ChatGPT security settings.", "", "")
		return
	}
	link := result.AuthURL
	if flow == "chatgptDeviceCode" {
		link = result.VerificationURL
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.User != nil ||
		(!strings.EqualFold(u.Host, "auth.openai.com") && !strings.EqualFold(u.Host, "chatgpt.com")) || result.LoginID == "" {
		update("Codex returned an invalid sign-in link.", "", "")
		return
	}
	update("Complete sign-in in your browser.", link, result.UserCode)
	for {
		msg, err := rpc.message()
		if err != nil {
			update("ChatGPT sign-in expired or was interrupted. Start it again.", "", "")
			return
		}
		if msg.Method == "account/login/completed" {
			var completed struct {
				LoginID string
				Success bool
			}
			if json.Unmarshal(msg.Params, &completed) == nil && completed.LoginID == result.LoginID {
				if completed.Success {
					update("Signed in with ChatGPT.", "", "")
				} else {
					update("ChatGPT sign-in failed. Start it again.", "", "")
				}
				return
			}
		}
	}
}
