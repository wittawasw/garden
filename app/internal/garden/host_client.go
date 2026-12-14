package garden

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

type hostClient struct {
	dir, server, key string
	login            codexLogin
	setup            map[string]string
	inventory        []hostRuntime
	checked          time.Time
	models           []string
	modelsRefresh    time.Time
	loginStatus      string
	quota            *codexQuotaResponse
	quotaRefresh     time.Time
	redemption       *hostCodexRedemption
}

func hostServer(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", errors.New("invalid Garden server URL")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || ip.IsLoopback())) {
		return "", errors.New("use HTTPS or a loopback HTTP URL")
	}
	return strings.TrimSuffix(raw, "/"), nil
}
func (c *hostClient) post(ctx context.Context, path, key string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.server+"/host-api/"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return hostHTTPError{resp.StatusCode, fmt.Sprintf("Garden %s: %d %s", path, resp.StatusCode, strings.TrimSpace(string(msg)))}
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 128<<20)).Decode(out)
	}
	return nil
}

type hostHTTPError struct {
	status  int
	message string
}

func (e hostHTTPError) Error() string { return e.message }

type hostIdentity struct{ Server, Key string }

func privateJSON(path string, v any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(v)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func EnrollHost(ctx context.Context, dir, server, token string) error {
	server, err := hostServer(server)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, "identity.json")
	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.New("host identity already exists or cannot be read")
	}
	key, err := hostToken()
	if err != nil {
		return err
	}
	name, err := os.Hostname()
	if err != nil {
		return err
	}
	c := hostClient{server: server}
	if err = c.post(ctx, "enroll", token, enrollment{name, runtime.GOOS + "/" + runtime.GOARCH, key}, nil); err != nil {
		return err
	}
	return privateJSON(path, hostIdentity{server, key})
}
func (c *hostClient) binary(kind string) string {
	if v := os.Getenv("GARDEN_" + strings.ToUpper(kind)); v != "" {
		return v
	}
	managed := filepath.Join(c.dir, "cli", "bin", kind)
	if _, err := os.Stat(managed); err == nil {
		return managed
	}
	return kind
}
func (c *hostClient) home() string { return filepath.Join(c.dir, "codex-home") }
func (c *hostClient) codexLaunch() runtimeLaunch {
	return runtimeLaunch{binary: c.binary("codex"), dir: c.dir,
		env: []string{"CODEX_HOME=" + c.home(), "OPENAI_API_KEY=", "CODEX_API_KEY="}}
}

func (c *hostClient) report(ctx context.Context, active int64) hostReport {
	login := c.login.status()
	if login.Status != c.loginStatus {
		c.loginStatus = login.Status
		c.checked = time.Time{}
		c.modelsRefresh = time.Time{}
		c.models = nil
		c.quota = nil
		c.quotaRefresh = time.Time{}
	}
	if time.Since(c.checked) > 20*time.Second {
		c.inventory = nil
		for _, kind := range []string{"codex", "opencode"} {
			rt := hostRuntime{Kind: kind, SetupStatus: c.setup[kind]}
			probe, cancel := context.WithTimeout(ctx, 4*time.Second)
			cmd := exec.CommandContext(probe, c.binary(kind), "--version")
			if b, e := cmd.Output(); e == nil {
				rt.Version = clip(strings.TrimSpace(string(b)), 160)
				rt.Ready = true
			}
			cancel()
			if kind == "codex" && rt.Ready {
				launch := c.codexLaunch()
				probe, cancel = context.WithTimeout(ctx, 4*time.Second)
				rt.Ready = launch.command(probe, "login", "status").Run() == nil
				cancel()
			}
			c.inventory = append(c.inventory, rt)
		}
		c.checked = time.Now()
	}
	for i := range c.inventory {
		rt := &c.inventory[i]
		if rt.Kind != "codex" {
			continue
		}
		if !rt.Ready {
			c.models = nil
			c.modelsRefresh = time.Time{}
		} else if active == 0 && !login.Pending && time.Now().After(c.modelsRefresh) {
			probe, cancel := context.WithTimeout(ctx, 6*time.Second)
			models, err := codexModels(probe, c.codexLaunch())
			cancel()
			if err == nil {
				c.models = models
				c.modelsRefresh = time.Now().Add(5 * time.Minute)
			} else {
				c.modelsRefresh = time.Now().Add(20 * time.Second)
			}
		}
		if !rt.Ready {
			c.quota = nil
			c.quotaRefresh = time.Time{}
		} else if active == 0 && !login.Pending && time.Now().After(c.quotaRefresh) {
			quota, err := readCodexQuota(ctx, c.codexLaunch())
			if err == nil {
				c.quota = &quota
			}
			c.quotaRefresh = time.Now().Add(time.Minute)
		}
		rt.Models = c.models
	}
	return hostReport{Runtimes: c.inventory, Login: login, Active: active, Quota: c.quota, Redemption: c.redemption}
}
func RunHost(ctx context.Context, dir string, once bool) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	dir = abs
	data, err := os.ReadFile(filepath.Join(dir, "identity.json"))
	if err != nil {
		return err
	}
	var identity hostIdentity
	if err = json.Unmarshal(data, &identity); err != nil {
		return err
	}
	server, err := hostServer(identity.Server)
	if err != nil {
		return err
	}
	c := hostClient{dir: dir, key: identity.Key, server: server}
	defer c.login.close()
	lock, err := os.OpenFile(filepath.Join(dir, "worker.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("this host client is already running")
	}
	if err = os.MkdirAll(c.home(), 0700); err != nil {
		return err
	}
	for ctx.Err() == nil {
		err = c.step(ctx)
		if once {
			return err
		}
		if err != nil {
			log.Print(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}
func (c *hostClient) step(ctx context.Context) error {
	pending := filepath.Join(c.dir, "result.json")
	if b, err := os.ReadFile(pending); err == nil {
		var result hostOutcome
		if err = json.Unmarshal(b, &result); err != nil {
			return err
		}
		if err = c.post(ctx, "result", c.key, result, nil); err != nil {
			return err
		}
		return os.Remove(pending)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var reply hostReply
	if err := c.post(ctx, "poll", c.key, c.report(ctx, 0), &reply); err != nil {
		return err
	}
	if reply.Reset != nil {
		c.redemption = &hostCodexRedemption{Key: reply.Reset.Key, Outcome: redeemHostCodexReset(ctx, c.codexLaunch(), *reply.Reset)}
		c.quota = nil
		c.quotaRefresh = time.Time{}
		return nil
	}
	c.redemption = nil
	if reply.Git != nil {
		return c.handleGit(ctx, *reply.Git)
	}
	if reply.Install != "" {
		packages := map[string]string{"codex": "@openai/codex", "opencode": "opencode-ai"}
		pkg, ok := packages[reply.Install]
		if !ok {
			return errors.New("unknown runtime install request")
		}
		installCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(installCtx, "npm", "install", "--global", "--prefix", filepath.Join(c.dir, "cli"), pkg)
		cmd.Dir = c.dir
		configureProcessGroup(cmd)
		if c.setup == nil {
			c.setup = make(map[string]string)
		}
		b, err := cmd.CombinedOutput()
		if err != nil {
			c.setup[reply.Install] = fmt.Sprintf("Install failed: %v %s", err, clip(string(b), 300))
		} else {
			c.setup[reply.Install] = "Installed"
		}
		c.checked = time.Time{}
		if reply.Install == "codex" {
			c.models = nil
			c.modelsRefresh = time.Time{}
		}
		return nil
	}
	if reply.Login {
		c.login.start(c.codexLaunch(), "chatgptDeviceCode")
	}
	if reply.Job == nil {
		return nil
	}
	j := reply.Job
	jobCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(3 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-jobCtx.Done():
				return
			case <-tick.C:
				var control hostReply
				report := c.report(jobCtx, j.Attempt)
				report.Output, _ = readTail(filepath.Join(c.attemptDir(j.Attempt), "attempt.log"), 32<<10)
				err := c.post(jobCtx, "poll", c.key, report, &control)
				var rejected hostHTTPError
				revoked := errors.As(err, &rejected) && rejected.status == http.StatusUnauthorized
				if revoked || (err == nil && control.Stop) {
					cancel()
					return
				}
				if err == nil && control.Login {
					c.login.start(c.codexLaunch(), "chatgptDeviceCode")
				}
			}
		}
	}()
	result := hostOutcome{Attempt: j.Attempt, Base: j.Base, Session: j.Session}
	err := c.executeJob(jobCtx, j, &result)
	cancel()
	<-done
	if err != nil {
		result.Error = err.Error()
	}
	if err = privateJSON(pending, result); err != nil {
		return err
	}
	if err = c.post(ctx, "result", c.key, result, nil); err != nil {
		return err
	}
	return os.Remove(pending)
}
func (c *hostClient) attemptDir(attempt int64) string {
	return filepath.Join(c.dir, fmt.Sprintf("attempt-%d", attempt))
}
func (c *hostClient) executeJob(ctx context.Context, j *hostJob, result *hostOutcome) error {
	root := c.attemptDir(j.Attempt)
	err := os.Mkdir(root, 0700)
	if err != nil {
		return err
	}
	// Keep the checkout for inspection if the process or transfer fails.
	dir := filepath.Join(root, "checkout")
	if repo, e := githubRepo(j.Repository); e == nil && repo == j.PublishRepo {
		_, err = (publishingGit{root, c.deployKey(j.Project, repo)}).run(ctx, "clone", "--no-checkout", "--", "git@github.com:"+repo+".git", dir)
	} else {
		_, err = gitOutput(ctx, root, "-c", "protocol.ext.allow=never", "clone", "--no-local", "--no-checkout", "--", j.Repository, dir)
	}
	if err != nil {
		return err
	}
	if _, err = gitOutput(ctx, dir, "checkout", "--detach", j.Base); err != nil {
		return fmt.Errorf("checkout starting revision (it must exist in the host repository): %w", err)
	}
	if err = applyPatch(ctx, dir, string(j.Patch)); err != nil {
		return err
	}
	before, err := snapshot(ctx, dir, "")
	if err != nil {
		return err
	}
	logfile, err := os.OpenFile(filepath.Join(root, "attempt.log"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer logfile.Close()
	defer func() { result.Log, _ = readTail(logfile.Name(), 2<<20) }()

	if j.Setup != "" {
		fmt.Fprintln(logfile, "[Garden] Preparing project dependencies")
		setup := exec.CommandContext(ctx, "/bin/sh", "-c", j.Setup)
		setup.Dir = dir
		setup.Stdout, setup.Stderr = logfile, logfile
		configureProcessGroup(setup)
		if err = runHostProcess(setup); err != nil {
			return fmt.Errorf("project setup failed: %w", err)
		}
		prepared, err := snapshot(ctx, dir, "")
		if err != nil {
			return err
		}
		if prepared.tree != before.tree || prepared.head != before.head {
			return errors.New("project setup changed source files")
		}
	}
	settings, err := os.MkdirTemp(c.dir, "runtime-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(settings)
	s := Store{dir: settings}
	rt := j.Runtime
	rt.Binary = c.binary(rt.Kind)
	if rt.Kind == "codex" {
		parent := filepath.Join(settings, "runtimes", "codex")
		if err = os.MkdirAll(parent, 0700); err != nil {
			return err
		}
		if err = os.Symlink(c.home(), filepath.Join(parent, "home")); err != nil {
			return err
		}
	}
	for path, data := range j.Files {
		if !filepath.IsLocal(path) {
			return errors.New("invalid attachment path")
		}
		full := filepath.Join(settings, path)
		if err = os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			return err
		}
		if err = os.WriteFile(full, data, 0600); err != nil {
			return err
		}
	}
	for _, cred := range j.Credentials {
		if !skillName.MatchString(cred.Provider) {
			return errors.New("invalid provider")
		}
		if err = s.saveCredential(rt.Kind, cred); err != nil {
			return err
		}
	}
	if rt.Kind == "opencode" {
		config, e := cleanOpenCodeConfig(rt.Config)
		if e != nil {
			return e
		}
		e = rewriteOpenCodeCredentials(config, func(v string) (string, error) {
			if openCodeReference.MatchString(v) {
				return v, nil
			}
			f, e := os.CreateTemp(settings, "config-secret-")
			if e != nil {
				return "", e
			}
			_, e = f.WriteString(v)
			e = errors.Join(e, f.Close())
			return "{file:" + f.Name() + "}", e
		})
		if e != nil {
			return e
		}
		b, e := json.Marshal(config)
		if e != nil {
			return e
		}
		rt.Config = string(b)
	}
	launch, err := s.launch(ctx, rt, j.Task.Profile.Model)
	if err != nil {
		return err
	}
	defer launch.close()
	if rt.Kind == "opencode" {
		if err := s.installRunSkills(rt.Kind, j.Task.Profile.Pinned); err != nil {
			return err
		}
	}
	if rt.Kind == "codex" && rt.AuthMode == "chatgpt" {
		quota, err := readCodexQuota(ctx, launch)
		if err == nil {
			result.Quota, _ = quota.hold(time.Now(), j.Task.Profile.Model)
		} else if j.RecheckQuota && ctx.Err() == nil {
			result.Quota = &codexHold{RetryAt: time.Now().Add(codexQuotaRecheck).Unix()}
		}
		if result.Quota != nil {
			return nil
		}
	}
	// Pinned skills are referenced by absolute path in the generated prompt.
	args, input := agentCommand(&s, j.Task, j.Session, launch.standalone)
	cmd := exec.CommandContext(ctx, launch.binary, append(launch.options, args...)...)
	configureProcessGroup(cmd)
	cmd.Dir = dir
	cmd.Env = runtimeEnvironment(cmd.Environ(), append(j.Env, launch.env...))
	cmd.Stdin = input
	cmd.Stdout, cmd.Stderr = logfile, logfile
	runErr := runHostProcess(cmd)
	capture, cancelCapture := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancelCapture()
	changes, err := snapshot(capture, dir, "")
	if err != nil {
		return err
	}
	patch, err := gitOutput(capture, dir, "diff", "--binary", "--no-ext-diff", "--no-textconv", before.tree, changes.tree)
	if err != nil {
		return err
	}
	result.Tree = changes.tree
	result.Patch = []byte(patch)
	result.Changed = changes.tree != before.tree
	parsed := readAgentLog(logfile.Name())
	if rt.Kind == "codex" && parsed.quota && ctx.Err() == nil {
		result.Quota = &codexHold{}
		if rt.AuthMode == "chatgpt" {
			if quota, err := readCodexQuota(ctx, launch); err == nil {
				if hold, _ := quota.hold(time.Now(), j.Task.Profile.Model); hold != nil {
					result.Quota = hold
				}
			}
		}
		return nil
	}
	if runErr != nil {
		return fmt.Errorf("%s failed: %w", rt.Kind, runErr)
	}
	if parsed.session != "" {
		result.Session = parsed.session
	}
	if parsed.failed {
		return errors.New("runtime reported a failed turn")
	}
	if parsed.blocked != "" {
		return errors.New(parsed.blocked)
	}
	fmt.Fprintln(logfile, "\n[Garden] Running acceptance check:", j.Task.Check)
	check := exec.CommandContext(ctx, "/bin/sh", "-c", j.Task.Check)
	configureProcessGroup(check)
	check.Dir = dir
	check.Stdout, check.Stderr = logfile, logfile
	err = runHostProcess(check)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	result.Passed = err == nil
	after, err := snapshot(ctx, dir, "")
	if err != nil {
		return err
	}
	if after.head != changes.head || after.tree != changes.tree {
		return errors.New("acceptance check changed the Git state")
	}
	return nil
}

func runHostProcess(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	err := cmd.Wait()
	if processAlive(cmd.Process.Pid) {
		if e := stopGroup(cmd.Process.Pid); e != nil && !errors.Is(e, os.ErrProcessDone) {
			return errors.Join(errProcessAlive, e)
		}
	}
	return err
}
