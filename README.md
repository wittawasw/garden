# Garden

Garden is a single-user dashboard for following development intents across local Git projects. A persistent scheduler runs Codex CLI or OpenCode CLI, captures checkpoints and Git changes, and independently runs the acceptance command.

## Run locally

Use macOS or Linux with Go 1.22+, Ruby with Bundler, Git, and a C compiler for the SQLite driver. Install and authenticate the CLIs you use before queuing an intent. OpenCode must support `opencode run --standalone --format json`, which isolates Garden runs from your interactive OpenCode service.

```sh
bundle install
export GARDEN_USERNAME=garden
export GARDEN_PASSWORD='replace-with-your-password'
make run
```

Open http://127.0.0.1:8080. Passwords must be 8–72 bytes. Garden listens on loopback by default. If exposing it beyond your computer, keep it behind HTTPS. Commands run with your local user's permissions, so register repositories you trust and use acceptance commands you intend to execute.

- Run Garden from the repository root. `make run` runs the Ruby migrations before starting the server. Use `make migrate` to create or migrate `.garden/garden.db` on its own. Garden stores logs, reference images, and worktrees in `.garden/`. Git ignores this directory.
- Set `GARDEN_DATA_DIR` to use another local directory. Relative paths are resolved from the working directory.
- `PORT` changes the port. The default is `8080`.
- `GARDEN_CODEX` and `GARDEN_OPENCODE` override the command paths.

## Run an intent

1. Use **Choose folder** to register a local Git repository with an initial commit. On Linux, the desktop dialog requires Zenity or KDialog.
2. Enter an outcome, constraints, a check command such as `go test ./...`, an agent, and an attempt limit. Attach an image if useful.
3. Save a draft or queue the intent. Garden creates a detached worktree from the project's HEAD. It serializes runs and preserves each worktree across attempts.
4. Watch output and review the saved checkpoint, acceptance result, Git diff, and checked tree. A successful check verifies the recorded tree. Garden leaves the worktree available for review and integration.

Garden backs off before retrying and pauses on stalled work, an explicit agent blocker, or an exhausted budget. If a process was interrupted by an unexpected shutdown, verify that it stopped and use **Release scheduler** before resuming. Garden will hold the queue until that recovery is resolved. A normal shutdown stops the active process group and preserves its progress. Each captured tree is retained under a local Git ref in `refs/garden/snapshots/`.

Run `make test` for the local suite.
