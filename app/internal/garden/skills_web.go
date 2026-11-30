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
			d.Skill = librarySkill{
				skillRevision: skillRevision{Name: name, Revision: f.Get("revision"), Required: f.Get("required")},
				Manifest:      f.Get("manifest"),
			}
			d.SkillSource = strings.TrimSpace(f.Get("source"))
			err = w.s.saveSkill(name, d.Skill.Revision, d.Skill.Manifest, d.SkillSource, d.Skill.Required)
			if err != nil {
				d.SkillView = "edit"
				if r.PathValue("name") == "" {
					d.SkillView = "new"
				}
				d.Error = err.Error()
				w.render(rw, http.StatusBadRequest, d)
				return
			}
		} else {
			err = w.s.skillAction(name, f.Get("action"))
		}
		if err != nil {
			http.Error(rw, err.Error(), 400)
			return
		}
		http.Redirect(rw, r, "/skills/"+name, 303)
		return
	}
	if r.URL.Path == "/skills/library/new" {
		d.SkillView = "new"
		w.render(rw, 200, d)
		return
	}
	d.SkillView = "list"
	d.Library, err = w.s.library()
	if err != nil {
		w.fail(rw, err)
		return
	}
	if name != "" {
		d.SkillView = "details"
		if r.URL.Path == "/skills/"+name+"/edit" {
			d.SkillView = "edit"
		}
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
