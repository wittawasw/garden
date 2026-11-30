package garden

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillRevisionAndLocalExposure(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	t.Setenv("HOME", t.TempDir())
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const name = "review-changes"
	const first = "---\nname: review-changes\ndescription: Review changes\n---\nFirst version\n"
	src := t.TempDir()
	must(os.WriteFile(filepath.Join(src, "SKILL.md"), []byte(first), 0600))
	must(os.Mkdir(filepath.Join(src, "scripts"), 0700))
	must(os.WriteFile(filepath.Join(src, "scripts", "review"), []byte("#!/bin/sh\n"), 0700))
	must(s.saveSkill(name, "", "", src, "REVIEW_TOKEN"))
	p := agentProfile{Managed: name}
	must(s.pinSkills(&p))
	v := p.Pinned[0]
	local, err := localSkill(name)
	must(err)
	must(os.MkdirAll(filepath.Dir(local), 0700))
	must(os.Mkdir(local, 0700))
	if s.skillAction(name, "expose") == nil {
		t.Fatal("overwrote existing local skill")
	}
	must(os.Remove(local))
	must(s.skillAction(name, "expose"))
	updated := strings.Replace(first, "First", "Second", 1)
	must(s.saveSkill(name, v.Revision, updated, "", ""))
	for _, kind := range []string{"codex", "opencode"} {
		must(s.installRunSkills(kind, p.Pinned))
	}
	for _, path := range []string{filepath.Join(s.dir, "runtimes", "codex", "home", "skills", name), filepath.Join(s.dir, "runtimes", "opencode", "config", "opencode", "skills", name), local} {
		data, err := os.ReadFile(filepath.Join(path, "SKILL.md"))
		must(err)
		want := first
		if path == local {
			want = updated
		}
		if string(data) != want {
			t.Fatalf("incorrect revision at %s", path)
		}
		info, err := os.Stat(filepath.Join(path, "scripts", "review"))
		must(err)
		if info.Mode()&0100 == 0 {
			t.Fatal("script lost executable mode")
		}
	}
	must(s.skillAction(name, "archive"))
	if _, err := os.Lstat(local); !os.IsNotExist(err) {
		t.Fatal("local link survived archive")
	}
	if s.pinSkills(&agentProfile{Managed: name}) == nil {
		t.Fatal("archived skill selectable")
	}
	must(s.installRunSkills("codex", p.Pinned))
	must(s.skillAction(name, "restore"))
}

func TestScopedVariablesReachRuntimeChild(t *testing.T) {
	s, _ := testStore(t)
	repo := repository(t)
	intent := insertIntent(t, s, repo, "Variable test", "codex", "true")
	i, err := s.intent(intent)
	if err != nil {
		t.Fatal(err)
	}
	p := Project{ID: i.ProjectID, Path: repo}
	if err = os.WriteFile(filepath.Join(repo, ".env"), []byte("LOCAL_MODEL=local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cli := fakeCLI(t, `if [ "${1-}" = "--version" ]; then echo "1.0"; exit; fi
/bin/sh -c 'printf "%s/%s" "$PROJECT_TOKEN" "$LOCAL_MODEL"'`)
	i.Profile = agentProfile{Runtime: "codex", Pinned: []skillRevision{{Name: "review", Required: "PROJECT_TOKEN"}}}
	if s.queueRequirements(i) == nil {
		t.Fatal("queued with missing requirement")
	}
	if err = s.changeVariable(p.ID, projectVariable{Name: "PROJECT_TOKEN", Scope: "both"}, "stored", "private-token", false); err != nil {
		t.Fatal(err)
	}
	if err = s.changeVariable(p.ID, projectVariable{Name: "LOCAL_MODEL", Scope: "codex"}, "dotenv", "", false); err != nil {
		t.Fatal(err)
	}
	if err = s.queueRequirements(i); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"codex", "opencode"} {
		r := agentRuntime{Kind: kind, Binary: cli, Config: "{}", AuthMode: "chatgpt"}
		l, err := s.launch(context.Background(), r, p, "")
		if err != nil {
			t.Fatal(err)
		}
		out, err := l.command(context.Background()).Output()
		l.close()
		if err != nil {
			t.Fatal(err)
		}
		want := "private-token/"
		if kind == "codex" {
			want += "local"
		}
		if string(out) != want {
			t.Fatalf("%s child received incorrect variables", kind)
		}
	}
	other, err := s.runtimeVariables(Project{ID: 999}, "codex")
	if err != nil || len(other) != 0 {
		t.Fatal("variables crossed project boundary")
	}
	if strings.Contains(profileSnapshot(i.Profile), "private-token") {
		t.Fatal("secret in snapshot")
	}
	vars, err := s.variables(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vars {
		if v.SecretFile != "" {
			info, err := os.Stat(filepath.Join(s.credentialsDir("projects"), v.SecretFile))
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("secret file permissions")
			}
		}
	}
	if err = s.changeVariable(p.ID, projectVariable{Name: "PROJECT_TOKEN"}, "", "", true); err != nil {
		t.Fatal(err)
	}
	if s.queueRequirements(i) == nil {
		t.Fatal("missing requirement after removing variable")
	}
}
