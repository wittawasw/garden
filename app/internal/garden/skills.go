package garden

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var managedName = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")

type skillRevision struct{ Name, Revision, Required string }
type librarySkill struct {
	skillRevision
	Archived, Exposed     bool
	Manifest, Description string
}

func (s *Store) skillDir(name string) string { return filepath.Join(s.dir, "skills", name) }
func (s *Store) revisionDir(v skillRevision) string {
	return filepath.Join(s.skillDir(v.Name), v.Revision, v.Name)
}
func localSkill(name string) (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".agents", "skills", name), err
}
func (s *Store) skill(name string) (librarySkill, error) {
	v := librarySkill{skillRevision: skillRevision{Name: name}}
	if !managedName.MatchString(name) || len(name) > 64 {
		return v, errors.New("Use a lowercase, hyphen-separated skill name of up to 64 characters.")
	}
	root := s.skillDir(name)
	rev, err := os.Readlink(filepath.Join(root, "current"))
	if errors.Is(err, fs.ErrNotExist) {
		rev, err = os.Readlink(filepath.Join(root, "archived"))
		v.Archived = true
	}
	if err != nil {
		return v, err
	}
	v.Revision = filepath.Base(filepath.Dir(rev))
	manifest, err := os.ReadFile(filepath.Join(s.revisionDir(v.skillRevision), "SKILL.md"))
	if err != nil {
		return v, err
	}
	v.Manifest = string(manifest)
	if meta, ok := readSkillMetadata(v.Manifest); ok {
		v.Description = meta.Description
	}
	req, err := os.ReadFile(filepath.Join(root, v.Revision, "required"))
	if err != nil {
		return v, err
	}
	v.Required = string(req)
	local, err := localSkill(name)
	if err != nil {
		return v, err
	}
	target, _ := os.Readlink(local)
	v.Exposed = target == filepath.Join(root, "current")
	return v, nil
}
func (s *Store) library() ([]librarySkill, error) {
	s.skillsMu.Lock()
	defer s.skillsMu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.dir, "skills"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result []librarySkill
	for _, e := range entries {
		v, err := s.skill(e.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, nil
}

func copySkill(src, dst string) error {
	if !filepath.IsAbs(src) {
		return errors.New("Enter an absolute skill directory path.")
	}
	var total int64
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			if !d.IsDir() {
				return errors.New("Choose a skill directory.")
			}
			return nil
		}
		top, _, _ := strings.Cut(rel, string(os.PathSeparator))
		switch top {
		case "SKILL.md", "agents", "scripts", "references", "assets":
		default:
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		out := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.Mkdir(out, 0700)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("Skill packages must contain regular files.")
		}
		total += info.Size()
		if total > 32<<20 {
			return errors.New("Skill package exceeds 32 MB.")
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		target, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|info.Mode().Perm()&0100)
		if err != nil {
			return err
		}
		_, err = io.CopyN(target, file, info.Size())
		return errors.Join(err, target.Close())
	})
}

type skillMetadata struct{ Name, Description string }

func readSkillMetadata(manifest string) (skillMetadata, bool) {
	content := strings.ReplaceAll(manifest, "\r\n", "\n")
	header, ok := strings.CutPrefix(content, "---\n")
	header, _, closed := strings.Cut(header, "\n---\n")
	var meta skillMetadata
	valid := ok && closed && yaml.Unmarshal([]byte(header), &meta) == nil
	return meta, valid
}

func validateManifest(name, manifest string) error {
	meta, valid := readSkillMetadata(manifest)
	if !valid || meta.Name != name || strings.TrimSpace(meta.Description) == "" || len(manifest) > 256<<10 {
		return errors.New("SKILL.md needs matching name and description in YAML frontmatter and must fit within 256 KB.")
	}
	return nil
}
func (s *Store) saveSkill(name, expected, manifest, src, required string) error {
	s.skillsMu.Lock()
	defer s.skillsMu.Unlock()
	old, err := s.skill(name)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if exists && (old.Revision != expected || old.Archived) || !exists && expected != "" {
		return errors.New("Skill changed. Reopen it before saving.")
	}
	required, err = normalizeNames(required, projectEnvName)
	if err != nil {
		return err
	}
	root := s.skillDir(name)
	if err = os.MkdirAll(root, 0700); err != nil {
		return err
	}
	revision, err := os.MkdirTemp(root, "rev-")
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			os.RemoveAll(revision)
		}
	}()
	dst := filepath.Join(revision, name)
	if err = os.Mkdir(dst, 0700); err != nil {
		return err
	}
	importing := src != ""
	if exists && !importing {
		src = s.revisionDir(old.skillRevision)
	}
	if src != "" {
		if err = copySkill(src, dst); err != nil {
			return err
		}
	}
	file := filepath.Join(dst, "SKILL.md")
	if importing {
		b, e := os.ReadFile(file)
		if e != nil {
			return e
		}
		manifest = string(b)
	}
	if err = validateManifest(name, manifest); err != nil {
		return err
	}
	if err = os.WriteFile(file, []byte(manifest), 0600); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(revision, "required"), []byte(required), 0600); err != nil {
		return err
	}
	tmp := filepath.Join(root, filepath.Base(revision)+".link")
	if err = os.Symlink(filepath.Join(filepath.Base(revision), name), tmp); err != nil {
		return err
	}
	defer os.Remove(tmp)
	err = os.Rename(tmp, filepath.Join(root, "current"))
	published = err == nil
	return err
}

func (s *Store) skillAction(name, action string) error {
	s.skillsMu.Lock()
	defer s.skillsMu.Unlock()
	v, err := s.skill(name)
	if err != nil {
		return err
	}
	local, err := localSkill(name)
	if err != nil {
		return err
	}
	current := filepath.Join(s.skillDir(name), "current")
	archived := filepath.Join(s.skillDir(name), "archived")
	switch action {
	case "expose":
		if v.Archived {
			return errors.New("Restore the skill first.")
		}
		if v.Exposed {
			return nil
		}
		if err = os.MkdirAll(filepath.Dir(local), 0700); err != nil {
			return err
		}
		err = os.Symlink(current, local)
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("Local Codex already has a skill named %s.", name)
		}
		return err
	case "hide", "archive":
		if v.Exposed {
			if err = os.Remove(local); err != nil {
				return err
			}
		}
		if action == "archive" && !v.Archived {
			return os.Rename(current, archived)
		}
		return nil
	case "restore":
		if v.Archived {
			return os.Rename(archived, current)
		}
		return nil
	}
	return errors.New("Unknown skill action.")
}

func (s *Store) pinSkills(p *agentProfile) error {
	s.skillsMu.Lock()
	defer s.skillsMu.Unlock()
	p.Pinned = nil
	for _, name := range strings.Fields(p.Managed) {
		v, err := s.skill(name)
		if err != nil || v.Archived {
			return fmt.Errorf("Skill %s is unavailable. Update the agent's selection.", name)
		}
		p.Pinned = append(p.Pinned, v.skillRevision)
	}
	return nil
}
func checkRequirements(p agentProfile, env []string) error {
	values := map[string]string{}
	for _, item := range env {
		k, v, _ := strings.Cut(item, "=")
		values[k] = v
	}
	for _, skill := range p.Pinned {
		for _, name := range strings.Fields(skill.Required) {
			if values[name] == "" {
				return fmt.Errorf("Skill %s requires project variable %s for %s.", skill.Name, name, runtimeLabel(p.Runtime))
			}
		}
	}
	return nil
}

// The scheduler serializes attempts. Only replace links to Garden revision directories.
func (s *Store) installRunSkills(kind string, pins []skillRevision) error {
	dir := filepath.Join(s.dir, "runtimes", kind, "home", "skills")
	if kind == "opencode" {
		dir = filepath.Join(s.dir, "runtimes", kind, "config", "opencode", "skills")
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if len(pins) == 0 {
			return nil
		}
		err = os.MkdirAll(dir, 0700)
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(dir, name)
		target, e := os.Readlink(path)
		if e == nil && filepath.Dir(filepath.Dir(target)) == s.skillDir(name) && filepath.Base(target) == name && strings.HasPrefix(filepath.Base(filepath.Dir(target)), "rev-") {
			if err = os.Remove(path); err != nil {
				return err
			}
		}
	}
	for _, v := range pins {
		target := s.revisionDir(v)
		if _, err = os.Stat(filepath.Join(target, "SKILL.md")); err != nil {
			return err
		}
		if err = os.Symlink(target, filepath.Join(dir, v.Name)); err != nil {
			return fmt.Errorf("Install skill %s: %w", v.Name, err)
		}
	}
	return nil
}
