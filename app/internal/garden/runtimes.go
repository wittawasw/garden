package garden

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type runtimeLaunch struct {
	binary, dir string
	options     []string
	env         []string
	standalone  bool
	close       func()
}

func (l runtimeLaunch) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, l.binary, append(l.options, args...)...)
	cmd.Dir = l.dir
	cmd.Env = runtimeEnvironment(cmd.Environ(), l.env)
	configureProcessGroup(cmd)
	return cmd
}

func runtimeEnvironment(base, extra []string) []string {
	env := make([]string, 0, len(base)+len(extra))
	for _, item := range base {
		name, _, _ := strings.Cut(item, "=")
		if name != "GARDEN_PASSWORD" {
			env = append(env, item)
		}
	}
	return append(env, extra...)
}

func cleanOpenCodeConfig(raw string) (map[string]any, error) {
	var config map[string]any
	if len(raw) > 128<<10 || json.Unmarshal([]byte(raw), &config) != nil || config == nil {
		return nil, errors.New("Enter a valid OpenCode JSON object under 128 KB.")
	}
	for _, key := range []string{"provider", "providers"} {
		if value, ok := config[key]; ok {
			providers, ok := value.(map[string]any)
			if !ok {
				return nil, errors.New("OpenCode provider settings must be JSON objects.")
			}
			for _, provider := range providers {
				item, ok := provider.(map[string]any)
				if !ok {
					return nil, errors.New("Each OpenCode provider must be a JSON object.")
				}
				for _, name := range []string{"options", "settings"} {
					if value, ok := item[name]; ok {
						if _, ok := value.(map[string]any); !ok {
							return nil, errors.New("OpenCode provider options and settings must be JSON objects.")
						}
					}
				}
			}
		}
	}
	return config, nil
}

func configObject(parent map[string]any, key string) map[string]any {
	if object, ok := parent[key].(map[string]any); ok {
		return object
	}
	object := make(map[string]any)
	parent[key] = object
	return object
}

func (s *Store) launch(ctx context.Context, r agentRuntime, project Project, model string, pins ...skillRevision) (runtimeLaunch, error) {
	binary, err := resolveBinary(r.Binary)
	if err != nil {
		return runtimeLaunch{}, err
	}
	dir := filepath.Join(s.dir, "runtimes", r.Kind)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return runtimeLaunch{}, err
	}
	env, err := s.runtimeVariables(project, r.Kind)
	if err != nil {
		return runtimeLaunch{}, err
	}
	if err = checkRequirements(agentProfile{Runtime: r.Kind, Pinned: pins}, env); err != nil {
		return runtimeLaunch{}, err
	}
	launch := runtimeLaunch{binary: binary, dir: dir, close: func() {}}
	if r.Kind == "codex" {
		home := filepath.Join(dir, "home")
		if err = os.MkdirAll(home, 0700); err != nil {
			return runtimeLaunch{}, err
		}
		launch.env = append(env, "CODEX_HOME="+home, "CODEX_API_KEY=", "OPENAI_API_KEY=")
		if r.AuthMode != "api" {
			return launch, nil
		}
		c, err := s.credential(r.Kind, "openai")
		if errors.Is(err, os.ErrNotExist) {
			return runtimeLaunch{}, errors.New("Add an OpenAI API key or switch the Codex runtime to ChatGPT sign-in.")
		}
		if err != nil {
			return runtimeLaunch{}, err
		}
		proxyURL, stop, err := c.proxy()
		if err != nil {
			return runtimeLaunch{}, err
		}
		launch.close = stop
		launch.options = []string{"-c", `model_provider="garden"`, "-c", `model_providers.garden.name="Garden"`,
			"-c", fmt.Sprintf("model_providers.garden.base_url=%q", proxyURL),
			"-c", `model_providers.garden.wire_api="responses"`}
		return launch, nil
	}

	config, err := cleanOpenCodeConfig(r.Config)
	if err != nil {
		return runtimeLaunch{}, err
	}
	if err := rewriteOpenCodeCredentials(config, s.resolveOpenCodeCredential); err != nil {
		return runtimeLaunch{}, err
	}
	launch.env = append(env, "OPENCODE_DISABLE_PROJECT_CONFIG=1", "OPENCODE_CONFIG=", "OPENCODE_CONFIG_DIR=",
		"XDG_CONFIG_HOME="+filepath.Join(dir, "config"), "OPENCODE_CONFIG_CONTENT={}")
	versionCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	version, err := launch.command(versionCtx, "--version").Output()
	if err != nil {
		return runtimeLaunch{}, errors.New("Could not read the OpenCode CLI version.")
	}
	launch.standalone = !strings.HasPrefix(strings.TrimSpace(string(version)), "1.")
	credentials, err := s.credentialList(r.Kind)
	if err != nil {
		return runtimeLaunch{}, err
	}
	var stops []func()
	launch.close = func() {
		for _, stop := range stops {
			stop()
		}
	}
	provider, _, _ := strings.Cut(model, "/")
	for _, info := range credentials {
		if model != "" && info.Provider != provider {
			continue
		}
		c, err := s.credential(r.Kind, info.Provider)
		if err != nil {
			launch.close()
			return runtimeLaunch{}, err
		}
		proxyURL, stop, err := c.proxy()
		if err != nil {
			launch.close()
			return runtimeLaunch{}, err
		}
		stops = append(stops, stop)
		providers, settings := "provider", "options"
		legacy, _ := config["provider"].(map[string]any)
		native, _ := config["providers"].(map[string]any)
		if launch.standalone && (native[c.Provider] != nil || legacy[c.Provider] == nil) {
			providers, settings = "providers", "settings"
		}
		options := configObject(configObject(configObject(config, providers), c.Provider), settings)
		options["baseURL"], options["apiKey"] = proxyURL, "garden-managed"
	}
	data, err := json.Marshal(config)
	if err != nil {
		launch.close()
		return runtimeLaunch{}, err
	}
	launch.env = append(launch.env, "OPENCODE_CONFIG_CONTENT="+string(data))
	return launch, nil
}

func (s *Store) runtimeModels(ctx context.Context, r agentRuntime) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if r.Kind == "codex" && r.AuthMode == "chatgpt" {
		models, err := s.hostCodexModels(ctx)
		if err != nil || len(models) > 0 {
			return models, err
		}
	}
	launch, err := s.launch(ctx, r, Project{}, "")
	if err != nil {
		return nil, err
	}
	defer launch.close()
	if r.Kind == "codex" {
		return codexModels(ctx, launch)
	}
	args := []string{"models"}
	if launch.standalone {
		args = append(args, "--standalone")
	}
	out, err := launch.command(ctx, args...).Output()
	if err != nil {
		return nil, errors.New("Could not list OpenCode models. Check the shared configuration and provider credentials.")
	}
	var models []string
	for _, line := range strings.Fields(string(out)) {
		if _, _, ok := strings.Cut(line, "/"); ok && modelID.MatchString(line) {
			models = append(models, line)
		}
	}
	sort.Strings(models)
	return models, nil
}

func (s *Store) hostCodexModels(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
 SELECT DISTINCT model.value
 FROM host_runtimes rt JOIN hosts h ON h.id=rt.host_id
 JOIN json_each(rt.models) model
 WHERE rt.kind='codex' AND rt.ready AND rt.enabled AND NOT h.revoked
 AND rt.auth_mode IN ('runtime', 'chatgpt')
 ORDER BY model.value`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var models []string
	for rows.Next() {
		var model string
		if err := rows.Scan(&model); err != nil {
			return nil, err
		}
		models = append(models, model)
	}
	return models, rows.Err()
}
