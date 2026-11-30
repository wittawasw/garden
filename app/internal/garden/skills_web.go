package garden

import (
	"net/http"
	"strings"
)

func (w *Web) skillsPage(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.page("skills", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	name := r.PathValue("name")
	if r.Method == "POST" {
		f := r.PostForm
		if name == "" {
			name = strings.TrimSpace(f.Get("name"))
		}
		if f.Get("action") == "save" {
			err = w.s.saveSkill(name, f.Get("revision"), f.Get("manifest"), strings.TrimSpace(f.Get("source")), f.Get("required"))
		} else {
			err = w.s.skillAction(name, f.Get("action"))
		}
		if err != nil {
			http.Error(rw, err.Error(), 400)
			return
		}
		http.Redirect(rw, r, "/skills", 303)
		return
	}
	d.Library, err = w.s.library()
	if err != nil {
		w.fail(rw, err)
		return
	}
	if name != "" {
		for _, v := range d.Library {
			if v.Name == name {
				d.Skill = v
			}
		}
		if d.Skill.Name == "" {
			http.NotFound(rw, r)
			return
		}
	}
	w.render(rw, 200, d)
}
func (s *Store) queueRequirements(i Intent) error {
	if len(i.Profile.Pinned) == 0 {
		return nil
	}
	p := Project{ID: i.ProjectID}
	if err := s.db.QueryRow("SELECT path,agent_env FROM projects WHERE id=?", p.ID).Scan(&p.Path, &p.AgentEnv); err != nil {
		return err
	}
	env, err := s.runtimeVariables(p, i.Agent)
	if err != nil {
		return err
	}
	return checkRequirements(i.Profile, env)
}
