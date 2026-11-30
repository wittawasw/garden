package garden

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

func (w *Web) chooseProjectDirectory(rw http.ResponseWriter, r *http.Request, _ string) {
	if !w.picker.TryLock() {
		http.Error(rw, "A folder chooser is already open.", http.StatusConflict)
		return
	}
	defer w.picker.Unlock()

	// Give the user time to browse without hitting the normal HTTP write timeout.
	const timeout = 5 * time.Minute
	_ = http.NewResponseController(rw).SetWriteDeadline(time.Now().Add(timeout + 5*time.Second))
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	path, err := chooseDirectory(ctx)
	if err != nil {
		log.Printf("Garden folder chooser: %v", err)
		http.Error(rw, "Could not open the folder chooser. Enter the repository path directly.", http.StatusServiceUnavailable)
		return
	}
	if path == "" {
		rw.WriteHeader(http.StatusNoContent)
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(struct {
		Path string `json:"path"`
	}{Path: path})
}

func chooseDirectory(ctx context.Context) (string, error) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "/usr/bin/osascript", "-e", `
try
    return POSIX path of (choose folder with prompt "Choose a Git repository")
on error number -128
    return ""
end try`)
	case "linux":
		if zenity, err := exec.LookPath("zenity"); err == nil {
			cmd = exec.CommandContext(ctx, zenity, "--file-selection", "--directory", "--title=Choose a Git repository")
		} else if kdialog, err := exec.LookPath("kdialog"); err == nil {
			cmd = exec.CommandContext(ctx, kdialog, "--title", "Choose a Git repository", "--getexistingdirectory", ".")
		} else {
			return "", errors.New("zenity or kdialog is required on Linux")
		}
	default:
		return "", fmt.Errorf("folder chooser unavailable on %s", runtime.GOOS)
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		var exitErr *exec.ExitError
		if runtime.GOOS == "linux" && errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && len(exitErr.Stderr) == 0 {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}
