package garden

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/joho/godotenv"
)

type agentRuntime struct {
	Kind, Binary, AuthMode, Config string
}

type agentProfile struct {
	ID                           int64
	Runtime, Name, Model, Prompt string
	Skills, Managed              string
	Pinned                       []skillRevision
	Archived                     bool
}

func runtimeLabel(kind string) string {
	switch kind {
	case "codex":
		return "Codex CLI"
	case "opencode":
		return "OpenCode CLI"
	default:
		return ""
	}
}

func resolveBinary(binary string) (string, error) {
	if binary == "" || (strings.ContainsRune(binary, os.PathSeparator) && !filepath.IsAbs(binary)) {
		return "", errors.New("Enter a command on PATH or an absolute executable path.")
	}
	found, err := exec.LookPath(binary)
	if err != nil {
		return "", errors.New("Garden could not find this executable.")
	}
	return found, nil
}

func (s *Store) runtime(kind string) (agentRuntime, error) {
	var r agentRuntime
	err := s.db.QueryRow("SELECT kind,binary,auth_mode,config FROM ai_runtimes WHERE kind=?", kind).
		Scan(&r.Kind, &r.Binary, &r.AuthMode, &r.Config)
	return r, err
}

func (s *Store) saveRuntime(r agentRuntime) error {
	_, err := s.db.Exec(`INSERT INTO ai_runtimes(kind,binary,auth_mode,config) VALUES(?,?,?,?)
 ON CONFLICT(kind) DO UPDATE SET binary=excluded.binary,auth_mode=excluded.auth_mode,config=excluded.config`,
		r.Kind, r.Binary, r.AuthMode, r.Config)
	return err
}

const profileFields = "id,runtime,name,model,prompt,skills,managed_skills,archived"

func scanProfile(row scanner) (agentProfile, error) {
	var p agentProfile
	err := row.Scan(&p.ID, &p.Runtime, &p.Name, &p.Model, &p.Prompt, &p.Skills, &p.Managed, &p.Archived)
	return p, err
}

func (s *Store) profile(id int64) (agentProfile, error) {
	return scanProfile(s.db.QueryRow("SELECT "+profileFields+" FROM ai_agents WHERE id=?", id))
}

func (s *Store) profiles(includeArchived bool) ([]agentProfile, error) {
	rows, err := s.db.Query("SELECT "+profileFields+" FROM ai_agents WHERE (? OR archived=0) ORDER BY name COLLATE NOCASE,id", includeArchived)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var profiles []agentProfile
	for rows.Next() {
		p, err := scanProfile(rows)
		if err != nil {
			return nil, err
		}
		profiles = append(profiles, p)
	}
	return profiles, rows.Err()
}

func (s *Store) saveProfile(p agentProfile) (sql.Result, error) {
	if p.ID == 0 {
		return s.db.Exec("INSERT INTO ai_agents(runtime,name,model,prompt,skills,managed_skills) VALUES(?,?,?,?,?,?)",
			p.Runtime, p.Name, p.Model, p.Prompt, p.Skills, p.Managed)
	}
	return s.db.Exec("UPDATE ai_agents SET name=?,model=?,prompt=?,skills=?,managed_skills=? WHERE id=? AND runtime=?",
		p.Name, p.Model, p.Prompt, p.Skills, p.Managed, p.ID, p.Runtime)
}

func profileSnapshot(p agentProfile) string {
	data, _ := json.Marshal(p)
	return string(data)
}

func (p agentProfile) instructions(kind string, store *Store) string {
	if p.ID == 0 {
		return ""
	}
	var b strings.Builder
	if p.Prompt != "" {
		fmt.Fprintf(&b, "Agent instructions:\n%s\n\n", p.Prompt)
	}
	if p.Skills != "" || p.Managed != "" {
		b.WriteString("Use these skills when doing the work:\n")
		for _, name := range strings.Fields(p.Skills) {
			if kind == "codex" {
				fmt.Fprintf(&b, "- $%s\n", name)
			} else {
				fmt.Fprintf(&b, "- Load %s by ID with the skill tool.\n", name)
			}
		}
		for _, skill := range p.Pinned {
			fmt.Fprintf(&b, "- Read the pinned %s skill from %q and use its supporting files.\n", skill.Name, filepath.Join(store.revisionDir(skill), "SKILL.md"))
		}
		b.WriteString("\n")
	}
	return b.String()
}

var (
	skillName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	modelID   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./:+#@-]{0,239}$`)
	envName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	namesList = strings.NewReplacer(",", " ", "\r", " ", "\n", " ")
)

func normalizeNames(raw string, valid func(string) bool) (string, error) {
	if len(raw) > 4096 {
		return "", errors.New("Too many names.")
	}
	var names []string
	seen := make(map[string]bool)
	for _, name := range strings.Fields(namesList.Replace(raw)) {
		if !valid(name) {
			return "", fmt.Errorf("Invalid name: %q", name)
		}
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	return strings.Join(names, "\n"), nil
}

func projectEnvName(name string) bool {
	upper := strings.ToUpper(name)
	for _, prefix := range []string{"GARDEN_", "CODEX_", "OPENCODE_CONFIG", "OPENCODE_DISABLE_", "XDG_", "LD_", "DYLD_", "GIT_"} {
		if strings.HasPrefix(upper, prefix) {
			return false
		}
	}
	switch upper {
	case "PATH", "HOME", "PWD", "TMPDIR", "SHELL", "NODE_OPTIONS", "BASH_ENV", "ENV":
		return false
	}
	return envName.MatchString(name)
}

func projectEnvironment(p Project) ([]string, error) {
	if p.AgentEnv == "" {
		return nil, nil
	}
	f, err := os.Open(filepath.Join(p.Path, ".env"))
	if err != nil {
		return nil, errors.New("Could not open the registered project's .env file.")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (256<<10)+1))
	if err != nil || len(data) > 256<<10 {
		return nil, errors.New("Could not read the project's .env file or it exceeds 256 KB.")
	}
	values, err := godotenv.Unmarshal(string(data))
	if err != nil {
		return nil, errors.New("The project's .env file is invalid.")
	}
	var env []string
	for _, name := range strings.Fields(p.AgentEnv) {
		value, ok := values[name]
		if !ok || strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("The project's .env needs a value for %s.", name)
		}
		env = append(env, name+"="+value)
	}
	return env, nil
}
