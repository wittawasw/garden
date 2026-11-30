package garden

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

type projectVariable struct{ Name, Scope, SecretFile string }

func (s *Store) variables(id int64) ([]projectVariable, error) {
	rows, err := s.db.Query("SELECT name,scope,secret_file FROM project_variables WHERE project_id=? ORDER BY name", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var vars []projectVariable
	for rows.Next() {
		var v projectVariable
		if err := rows.Scan(&v.Name, &v.Scope, &v.SecretFile); err != nil {
			return nil, err
		}
		vars = append(vars, v)
	}
	return vars, rows.Err()
}

func (s *Store) runtimeVariables(p Project, kind string) ([]string, error) {
	if p.ID == 0 && p.AgentEnv == "" {
		return nil, nil
	}
	s.envMu.Lock()
	defer s.envMu.Unlock()
	vars, err := s.variables(p.ID)
	if err != nil {
		return nil, err
	}
	if kind != "opencode" {
		p.AgentEnv = ""
	}
	var env []string
	for _, v := range vars {
		if v.Scope != "both" && v.Scope != kind {
			continue
		}
		if v.SecretFile == "" {
			p.AgentEnv += "\n" + v.Name
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.credentialsDir("projects"), v.SecretFile))
		if err != nil {
			return nil, fmt.Errorf("Could not read project variable %s.", v.Name)
		}
		env = append(env, v.Name+"="+string(b))
	}
	dotenv, err := projectEnvironment(p)
	return append(env, dotenv...), err
}

func (s *Store) changeVariable(id int64, v projectVariable, source, value string, remove bool) error {
	s.envMu.Lock()
	defer s.envMu.Unlock()
	if !projectEnvName(v.Name) {
		return errors.New("Invalid or reserved variable name.")
	}
	var previous string
	err := s.db.QueryRow("SELECT secret_file FROM project_variables WHERE project_id=? AND name=?", id, v.Name).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	dir := s.credentialsDir("projects")
	if remove {
		_, err = s.db.Exec("DELETE FROM project_variables WHERE project_id=? AND name=?", id, v.Name)
	} else {
		if v.Scope != "both" && runtimeLabel(v.Scope) == "" {
			return errors.New("Choose a runtime scope.")
		}
		if v.Name == "OPENAI_API_KEY" && v.Scope != "opencode" {
			return errors.New("Codex manages OPENAI_API_KEY through its runtime authentication settings.")
		}
		switch source {
		case "stored":
			if value == "" && previous != "" {
				v.SecretFile = previous
			} else {
				if strings.ContainsRune(value, 0) || len(value) > 65536 {
					return errors.New("Invalid variable value.")
				}
				if err = os.MkdirAll(dir, 0700); err != nil {
					return err
				}
				f, e := os.CreateTemp(dir, "var-")
				if e != nil {
					return e
				}
				_, e = f.WriteString(value)
				if e = errors.Join(e, f.Sync(), f.Close()); e != nil {
					os.Remove(f.Name())
					return e
				}
				v.SecretFile = filepath.Base(f.Name())
			}
		case "dotenv":
		default:
			return errors.New("Choose a variable source.")
		}
		_, err = s.db.Exec("INSERT INTO project_variables(project_id,name,scope,secret_file) VALUES(?,?,?,?) ON CONFLICT(project_id,name) DO UPDATE SET scope=excluded.scope,secret_file=excluded.secret_file", id, v.Name, v.Scope, v.SecretFile)
	}
	if err != nil {
		if v.SecretFile != "" && previous != v.SecretFile {
			os.Remove(filepath.Join(dir, v.SecretFile))
		}
		return err
	}
	if previous != "" && previous != v.SecretFile {
		return os.Remove(filepath.Join(dir, previous))
	}
	return nil
}

func (w *Web) variablePage(rw http.ResponseWriter, r *http.Request, csrf string) {
	id := idValue(r.PathValue("id"))
	d, err := w.page("variables", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	for _, p := range d.Projects {
		if p.ID == id {
			d.Project = p
		}
	}
	if d.Project.ID == 0 {
		http.NotFound(rw, r)
		return
	}
	if r.Method == "POST" {
		v := projectVariable{Name: r.PostForm.Get("name"), Scope: r.PostForm.Get("scope")}
		if err = w.s.changeVariable(id, v, r.PostForm.Get("source"), r.PostForm.Get("value"), r.PostForm.Get("action") == "remove"); err != nil {
			http.Error(rw, err.Error(), 400)
			return
		}
		http.Redirect(rw, r, r.URL.Path, 303)
		return
	}
	d.Variables, err = w.s.variables(id)
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, 200, d)
}
