# Garden

Garden is a single-user dashboard for following development intents across local Git projects. A persistent scheduler runs Codex CLI or OpenCode CLI, captures checkpoints and Git changes, and independently runs the acceptance command.

## Run locally

Use macOS or Linux with Go 1.22+, Ruby with Bundler, Git, and a C compiler for the SQLite driver. Install the CLIs you plan to register in Garden.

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
- `GARDEN_CODEX` and `GARDEN_OPENCODE` set the initial executable paths shown in the runtime form.

## Set up AI agents

1. Open **Menu → Settings → Runtimes → New Runtime** and choose the CLI you want to set up. For Codex, choose **Sign in with ChatGPT** and complete the browser flow. Use a device code when the browser cannot reach the Codex callback.
2. For OpenCode, paste the shared `opencode.json` in its runtime settings. Garden stores inline credentials in owner-only files and shows references in the editor. Existing OpenCode environment and file references are preserved. You can also use the separate credential form for providers that expose a `/models` endpoint.
3. Create a named agent under the runtime, pick a model, enter its prompt, and select its Garden skills. Other installed skills can be referenced by name. Create multiple agents to reuse the same runtime with different settings.
4. Open **Skills** to create a SKILL.md or import a skill from an absolute local folder, including its scripts, references, assets, and agent metadata. List any required project variable names. Queuing an intent pins each selected revision for every retry. **Expose to local Codex** adds a user-level link that follows future edits. Archiving removes the link and keeps queued revisions available.
5. Open the project's **Environment variables** to store a value privately or read it from the registered checkout's `.env`. New variables default to both Codex CLI and OpenCode CLI. Choose a single runtime to restrict a variable. Garden resolves values for each attempt and validates skill requirements when queuing and launching. Standalone Codex sessions use their own environment.

Garden stores managed credential values in owner-only files under its data directory. The web UI shows only credential status.

**Codex Usage** on the **Runtimes** page shows ChatGPT quota windows and 30 days of token usage recorded by Garden from completed Codex turns. When Codex reaches quota, Garden holds the Codex queue and preserves the worktree, session, and remaining attempt budget. Garden rechecks quota before resuming after a reported reset. For holds that require manual release, use **Release Codex queue** after restoring quota.

## Run an intent

1. Use **Choose folder** to register a local Git repository with an initial commit. On Linux, the desktop dialog requires Zenity or KDialog.
2. Enter an outcome, constraints, a check command such as `go test ./...`, a named agent, and an attempt limit. Attach an image if useful. The model, prompt, and skill selection are saved when the intent is queued so retries use the same agent settings.
3. Save a draft or queue the intent. Garden creates a detached worktree from the project's HEAD. It serializes runs and preserves each worktree across attempts.
4. Watch output and review the saved checkpoint, acceptance result, Git diff, and checked tree. A successful check applies the verified changes to the registered project checkout without staging or committing them. Garden keeps the intent worktree for review. If checkout changes conflict, resolve them in the project and select **Retry integration** to apply the same verified changes.

Garden backs off before retrying and pauses on stalled work, an explicit agent blocker, or an exhausted budget. If a process was interrupted by an unexpected shutdown, verify that it stopped and use **Release scheduler** before resuming. Garden will hold the queue until that recovery is resolved. A normal shutdown stops the active process group and preserves its progress. Each captured tree is retained under a local Git ref in `refs/garden/snapshots/`.

Run `make test` for the local suite.

## Garden Assistant

Open **Settings → Assistant**. Use **Manage providers** to add an OpenAI-compatible API base URL and optional API key. Select the provider, enter its model ID, and edit the system prompt. Check **Enable assistant**, save, and select **Open assistant**. The endpoint must support streaming Chat Completions and function calls.

Ask “Draft an intent to add an undo button after deleting a note in Project A.” Reopen a saved chat to continue. Search intents by keywords, project or status, inspect their settings and attempts, edit eligible intents, or ask the assistant to queue one. Drafts need an execution agent and an acceptance command before queuing.

Settings → MCP lists Internal MCP and its tools. Enabling the assistant enables Internal MCP. Disable the assistant before disabling Internal MCP.

The same tools and instructions are available to local MCP clients. Set GARDEN_MCP_TOKEN to a private random token before starting Garden to enable POST /mcp on its loopback port. Configure a Streamable HTTP client with that endpoint and an Authorization bearer token. The token grants access to project and agent discovery, intent search and details, draft creation, intent editing and queuing across the workspace.
