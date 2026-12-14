package garden

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

func (c *hostClient) hostRoot() string {
	if c.root != "" {
		return c.root
	}
	return c.dir
}

func (c *hostClient) supervise(ctx context.Context, once bool) error {
	workers := map[int64]bool{}
	var wg sync.WaitGroup
	defer wg.Wait()
	for ctx.Err() == nil {
		var list instanceList
		err := c.post(ctx, "instances", c.key, struct{}{}, &list)
		if err == nil && list.Git != nil {
			err = c.handleGit(ctx, *list.Git)
		}
		if err != nil {
			if once {
				return err
			}
			log.Print(err)
		}
		for _, rt := range list.Runtimes {
			if workers[rt.ID] {
				continue
			}
			dir := filepath.Join(c.dir, "runtimes", fmt.Sprint(rt.ID))
			// Preserve the enrolled Codex home and any pending result from older clients.
			if _, err := os.Stat(c.home()); rt.Name == "codex" && err == nil {
				dir = c.dir
			}
			worker := &hostClient{root: c.dir, dir: dir, instance: rt, server: c.server, key: c.key}
			if once {
				if err := worker.runInstance(ctx, true); err != nil {
					return err
				}
				continue
			}
			workers[rt.ID] = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				worker.runInstance(ctx, false)
			}()
		}
		if once {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

func (c *hostClient) runInstance(ctx context.Context, once bool) error {
	defer c.login.close()
	for ctx.Err() == nil {
		err := os.MkdirAll(c.home(), 0700)
		if err == nil {
			err = c.step(ctx)
		}
		if once {
			return err
		}
		if err != nil {
			log.Printf("runtime %d: %v", c.instance.ID, err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

func (c *hostClient) install(ctx context.Context, reply hostReply) error {
	packages := map[string]string{"codex": "@openai/codex", "opencode": "opencode-ai"}
	pkg, ok := packages[reply.Install]
	if !ok || reply.Install != c.instance.Kind || reply.Operation == "" {
		return errors.New("invalid runtime install request")
	}
	progress := installReport{ID: c.instance.ID, Operation: reply.Operation}
	installCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	stage, err := os.MkdirTemp(c.dir, "release-")
	if err != nil {
		return c.installFailure(ctx, progress, err)
	}
	activated := false
	defer func() {
		if !activated {
			os.RemoveAll(stage)
		}
	}()
	lock, err := os.OpenFile(filepath.Join(c.dir, "install.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return c.installFailure(ctx, progress, err)
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return c.installFailure(ctx, progress, err)
	}
	cmd := exec.CommandContext(installCtx, "npm", "install", "--global", "--prefix", stage, pkg)
	cmd.ExtraFiles = []*os.File{lock}
	cmd.Dir = c.dir
	configureProcessGroup(cmd)
	logFile, err := os.OpenFile(filepath.Join(c.dir, "install.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return c.installFailure(ctx, progress, err)
	}
	defer logFile.Close()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	done := make(chan error, 1)
	go func() { done <- runHostProcess(cmd) }()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			c.checked = time.Time{}
			c.modelsRefresh = time.Time{}
			if err == nil {
				// Check the lease again before replacing a working installation.
				if err = c.post(installCtx, "install", c.key, progress, nil); err != nil {
					return err
				}
				executable := filepath.Join(stage, "bin", reply.Install)
				if info, e := os.Stat(executable); e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
					return c.installFailure(ctx, progress, errors.New("npm did not install an executable"))
				}
				current := filepath.Join(c.dir, "current")
				previous, _ := os.Readlink(current)
				link := filepath.Join(stage, "next")
				if err = os.Symlink(filepath.Base(stage), link); err != nil {
					return c.installFailure(ctx, progress, err)
				}
				if err = os.Rename(link, current); err != nil {
					return c.installFailure(ctx, progress, err)
				}
				activated = true
				if filepath.Base(previous) == previous && strings.HasPrefix(previous, "release-") {
					os.RemoveAll(filepath.Join(c.dir, previous))
				}
			}
			progress.Status = "Installed"
			if installCtx.Err() != nil {
				progress.Status = "Timed out"
			} else if err != nil {
				tail, _ := readTail(logFile.Name(), 4096)
				progress.Status = fmt.Sprintf("Failed: %v %s", err, clip(tail, 300))
				for _, code := range []string{"EAI_AGAIN", "ECONNRESET", "ETIMEDOUT", "ECONNREFUSED", "E503", "E502", "E429"} {
					if strings.Contains(tail, code) {
						progress.Transient = true
						break
					}
				}
			}
			return c.post(ctx, "install", c.key, progress, nil)
		case <-tick.C:
			heartbeat, stop := context.WithTimeout(installCtx, 5*time.Second)
			err := c.post(heartbeat, "install", c.key, progress, nil)
			stop()
			if err != nil {
				cancel()
				<-done
				return err
			}
		}
	}
}

func (c *hostClient) installFailure(ctx context.Context, p installReport, cause error) error {
	p.Status = "Failed: " + cause.Error()
	return errors.Join(cause, c.post(ctx, "install", c.key, p, nil))
}
