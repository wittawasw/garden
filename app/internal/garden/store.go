package garden

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

type Store struct {
	skillsMu, envMu sync.Mutex
	db              *sql.DB
	dir             string
	lock            *os.File
}

type Project struct {
	GithubRepo, Target   string
	ID                   int64
	Name, Path, AgentEnv string
}

type Intent struct {
	ID, ProjectID, Due                                                              int64
	Title, Goal, Check, Agent, Status, Checkpoint, Reason, Image, ProjectName, Base string
	Attempts, Budget                                                                int
	Profile                                                                         agentProfile
}

func (i Intent) AgentLabel() string {
	if i.Profile.Name != "" {
		return i.Profile.Name
	}
	return runtimeLabel(i.Agent)
}

type Attempt struct {
	PRNumber, PRMergedAt                                                               int64
	PRState, PRMergeSHA                                                                string
	ReviewTitle, ReviewBody, ReviewError                                               string
	PublishState, PublishRepo, PublishTarget, PublishBranch, PublishSHA, PublishDetail string
	ID, IntentID, Started, Finished                                                    int64
	Status, Session, Head, Tree, Diff, Summary                                         string
	PGID                                                                               int
	codexUsage                                                                         *codexTokens
	codexHold                                                                          *codexHold
}

func Open(dir string) (*Store, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, sub := range []string{dir, filepath.Join(dir, "runs"), filepath.Join(dir, "worktrees"), filepath.Join(dir, "images")} {
		if err := os.MkdirAll(sub, 0700); err != nil {
			return nil, err
		}
	}
	lock, err := os.OpenFile(filepath.Join(dir, "garden.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("lock Garden data directory: %w", err)
	}
	dsn := url.URL{Scheme: "file", Path: filepath.Join(dir, "garden.db"), RawQuery: "_journal_mode=WAL&_synchronous=FULL&_foreign_keys=on&_busy_timeout=5000"}
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		lock.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dir: dir, lock: lock}
	if err = s.checkSchema(); err != nil {
		s.Close()
		return nil, err
	}
	if err = s.recoverRuns(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) checkSchema() error {
	var tables int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema
 WHERE type = 'table' AND name IN ('projects', 'intents', 'attempts', 'sessions', 'ai_runtimes', 'ai_agents', 'codex_quota_holds', 'runtimes','project_variables','ai_providers','provider_agents','assistant_settings','mcp_resources','assistant_chats','assistant_turns','hosts','host_runtimes','host_pairings','host_projects','host_git_tasks','github_pull_requests','host_codex_accounts')`).Scan(&tables); err != nil {
		return fmt.Errorf("check Garden database schema: %w", err)
	}
	var runtimeColumns int
	if tables != 22 || s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('attempts') WHERE name='runtime_id'").Scan(&runtimeColumns) != nil || runtimeColumns != 1 {
		return errors.New("Garden database schema is incomplete: run make migrate")
	}
	return nil
}

func (s *Store) Close() { s.db.Close(); s.lock.Close() }

const intentFields = `i.id, i.project_id, i.title, i.goal, i.check_cmd, i.agent, i.status, i.checkpoint,
i.reason, i.image, i.attempts, i.budget, i.due, p.name, i.base, i.agent_profile`

type scanner interface{ Scan(...any) error }

func readIntent(row scanner) (Intent, error) {
	var i Intent
	var profile string
	err := row.Scan(&i.ID, &i.ProjectID, &i.Title, &i.Goal, &i.Check, &i.Agent, &i.Status, &i.Checkpoint, &i.Reason, &i.Image, &i.Attempts, &i.Budget, &i.Due, &i.ProjectName, &i.Base, &profile)
	if err == nil && profile != "" {
		err = json.Unmarshal([]byte(profile), &i.Profile)
	}
	return i, err
}

func (s *Store) intents(project int64) ([]Intent, error) {
	rows, err := s.db.Query(`SELECT `+intentFields+` FROM intents i JOIN projects p ON p.id=i.project_id
 WHERE (?=0 OR i.project_id=?) ORDER BY CASE i.status WHEN 'running' THEN 0 WHEN 'interrupted' THEN 1 WHEN 'queued' THEN 2 ELSE 3 END,i.id DESC`, project, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Intent
	for rows.Next() {
		i, err := readIntent(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, i)
	}
	return list, rows.Err()
}

func (s *Store) intent(id int64) (Intent, error) {
	return readIntent(s.db.QueryRow("SELECT "+intentFields+" FROM intents i JOIN projects p ON p.id=i.project_id WHERE i.id=?", id))
}

func (s *Store) projects() ([]Project, error) {
	rows, err := s.db.Query("SELECT id,name,path,agent_env,github_repo,target_branch FROM projects ORDER BY name,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var projects []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Name, &p.Path, &p.AgentEnv, &p.GithubRepo, &p.Target); err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

func (s *Store) attempts(id int64) ([]Attempt, error) {
	rows, err := s.db.Query(`SELECT a.id,intent_id,started,finished,status,session,head,tree,diff,summary,pgid,COALESCE(g.state,''),COALESCE(g.repo,''),COALESCE(g.target,''),COALESCE(g.branch,''),COALESCE(g.sha,''),COALESCE(g.detail,''),COALESCE(pr.number,0),COALESCE(pr.state,''),COALESCE(pr.merge_sha,''),COALESCE(pr.merged_at,0)
 FROM attempts a LEFT JOIN host_git_tasks g ON g.attempt_id=a.id LEFT JOIN github_pull_requests pr ON pr.attempt_id=a.id WHERE intent_id=? ORDER BY a.id DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var attempts []Attempt
	for rows.Next() {
		var a Attempt
		if err := rows.Scan(&a.ID, &a.IntentID, &a.Started, &a.Finished, &a.Status, &a.Session, &a.Head, &a.Tree, &a.Diff, &a.Summary, &a.PGID, &a.PublishState, &a.PublishRepo, &a.PublishTarget, &a.PublishBranch, &a.PublishSHA, &a.PublishDetail, &a.PRNumber, &a.PRState, &a.PRMergeSHA, &a.PRMergedAt); err != nil {
			return nil, err
		}
		attempts = append(attempts, a)
	}
	return attempts, rows.Err()
}

func (s *Store) recoverRuns() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE intents SET status='interrupted',reason='Garden stopped during an attempt. Confirm its processes have exited to release the queue.'
 WHERE id IN (SELECT intent_id FROM attempts WHERE status='running' AND host_id IS NULL)`); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE attempts SET status='interrupted',finished=? WHERE status='running' AND host_id IS NULL", time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) claimForHost(host int64) (Intent, Project, Attempt, error) {
	return s.claimRuntime(host, 0)
}
func (s *Store) claimRuntime(host, runtimeID int64) (Intent, Project, Attempt, error) {
	if host <= 0 {
		return Intent{}, Project{}, Attempt{}, sql.ErrNoRows
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Intent{}, Project{}, Attempt{}, err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	i, err := readIntent(tx.QueryRow(`SELECT `+intentFields+` FROM intents i JOIN projects p ON p.id=i.project_id
 WHERE i.status='queued' AND i.due<=? AND NOT EXISTS (SELECT 1 FROM intents WHERE status='interrupted')
 AND EXISTS (SELECT 1 FROM host_projects hp JOIN host_runtimes hr ON hr.host_id=hp.host_id
 WHERE hp.project_id=i.project_id AND hp.host_id=? AND hr.kind=i.agent AND hr.enabled AND hr.ready
 AND ((?=0 AND hr.name=hr.kind) OR hr.id=?) AND hr.operation=''
 AND NOT EXISTS (SELECT 1 FROM codex_quota_holds q WHERE q.runtime=i.agent AND q.runtime_id IN (0,hr.id) AND (q.retry_at=0 OR q.retry_at>?))
 AND NOT EXISTS (SELECT 1 FROM attempts WHERE status='running' AND runtime_id=hr.id))
 ORDER BY i.due,i.id LIMIT 1`, now, host, runtimeID, runtimeID, now))
	if err != nil {
		return i, Project{}, Attempt{}, err
	}
	p := Project{ID: i.ProjectID, Name: i.ProjectName}
	if err = tx.QueryRow("SELECT path,agent_env FROM projects WHERE id=?", p.ID).Scan(&p.Path, &p.AgentEnv); err != nil {
		return i, p, Attempt{}, err
	}
	var a Attempt
	a.IntentID = i.ID
	err = tx.QueryRow("SELECT session FROM attempts WHERE intent_id=? ORDER BY id DESC LIMIT 1", i.ID).Scan(&a.Session)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return i, p, a, err
	}
	result, err := tx.Exec("INSERT INTO attempts(intent_id,started,host_id,runtime_id) SELECT ?,?,?,id FROM host_runtimes WHERE host_id=? AND kind=? AND ((?=0 AND name=kind) OR id=?)", i.ID, now, host, host, i.Agent, runtimeID, runtimeID)
	if err != nil {
		return i, p, a, err
	}
	if a.ID, err = result.LastInsertId(); err != nil {
		return i, p, a, err
	}
	i.Attempts++
	if _, err = tx.Exec("UPDATE intents SET status='running',attempts=?,reason='' WHERE id=?", i.Attempts, i.ID); err != nil {
		return i, p, a, err
	}
	return i, p, a, tx.Commit()
}

func (s *Store) finish(a Attempt, state, reason, checkpoint string, due int64, integrate func() error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current string
	if err = tx.QueryRow("SELECT status FROM intents WHERE id=?", a.IntentID).Scan(&current); err != nil {
		return err
	}
	if state != "interrupted" {
		switch current {
		case "pausing":
			state, reason, a.Status = "paused", "Paused by you.", "paused"
		case "cancelling":
			state, reason, a.Status = "cancelled", "Cancelled by you.", "cancelled"
		}
	}
	if state == "complete" && integrate != nil {
		if err := integrate(); err != nil {
			state, a.Status = "blocked", "integration-blocked"
			reason = integrationBlockedReason(err)
		}
	}
	var input, output any
	if a.codexUsage != nil {
		input, output = a.codexUsage.Input, a.codexUsage.Output
	}
	if _, err = tx.Exec(`UPDATE attempts SET status=?,finished=?,session=?,head=?,tree=?,diff=?,summary=?,codex_input_tokens=?,codex_output_tokens=? WHERE id=?`,
		a.Status, time.Now().Unix(), a.Session, a.Head, a.Tree, a.Diff, a.Summary, input, output, a.ID); err != nil {
		return err
	}
	refund := 0
	if a.codexHold == nil && state == "complete" {
		if _, err = tx.Exec(`DELETE FROM codex_quota_holds WHERE runtime='codex' AND retry_at>0 AND retry_at<=?
 AND runtime_id IN (0,(SELECT runtime_id FROM attempts WHERE id=?)) AND EXISTS (SELECT 1 FROM intents WHERE id=? AND agent='codex')`, time.Now().Unix(), a.ID, a.IntentID); err != nil {
			return err
		}
	}
	if a.codexHold != nil && state == "queued" {
		if _, err = tx.Exec(`INSERT INTO codex_quota_holds(runtime,retry_at,model,runtime_id) SELECT 'codex',?,?,COALESCE(runtime_id,0) FROM attempts WHERE id=?
 ON CONFLICT(runtime,runtime_id) DO UPDATE SET retry_at=excluded.retry_at,model=excluded.model`, a.codexHold.RetryAt, a.codexHold.Model, a.ID); err != nil {
			return err
		}
		refund = 1
	}
	if _, err = tx.Exec(`UPDATE intents SET status=?,reason=?,due=?,attempts=attempts-?,checkpoint=CASE WHEN ?='' THEN checkpoint ELSE ? END WHERE id=?`,
		state, reason, due, refund, checkpoint, checkpoint, a.IntentID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) logPath(id int64) string {
	return filepath.Join(s.dir, "runs", fmt.Sprintf("%d.log", id))
}

func (s *Store) workPath(id int64) string { return filepath.Join(s.dir, "worktrees", fmt.Sprint(id)) }

func (s *Store) imagePath(name string) string {
	return filepath.Join(s.dir, "images", filepath.Base(name))
}

func clip(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "") + "\n[Truncated]"
}
