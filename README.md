# Garden

Garden is a single-user dashboard for following development intents across local Git projects. A persistent scheduler runs Codex CLI or OpenCode CLI, captures checkpoints and Git changes, and independently runs the acceptance command.

## System requirements

The CPU, memory, and disk figures below are untested sizing estimates for small repositories. Garden has no verified hardware minimum.

- **Main server** — 1 vCPU, 1 GB RAM, and 10 GB free disk. Use macOS or Linux, Git, local storage for SQLite, Ruby with Bundler for migrations, and Overmind for the standard startup. A source build requires Go 1.22+ and a C compiler. Remote clients connect over HTTPS.
- **Client host** — 2 vCPUs, 4 GB RAM, and 20 GB free disk. Use macOS or Linux on x86-64 or ARM64, the prebuilt `garden-host` binary, Git, and an authenticated Codex or OpenCode CLI. The in-app CLI installer requires Node.js and npm. The host needs outbound HTTPS to Garden and access to the repository and model provider.

Size the client for the project's build and test commands.

## Run locally

Use macOS or Linux with Go 1.22+, Ruby with Bundler, Git, Overmind, and a C compiler for the SQLite driver. Install the CLIs on the paired host that will run jobs.

```sh
bundle install
cp -n .env.example .env
```

Set `GARDEN_USERNAME` and `GARDEN_PASSWORD` in `.env` before starting Garden.

```sh
make run
```

Open http://127.0.0.1:8080. Passwords must be 8–72 bytes. Garden listens on loopback by default. If exposing it beyond your computer, keep it behind HTTPS. Commands run with your local user's permissions, so register repositories you trust and use acceptance commands you intend to execute.

- Run Garden from the repository root. `make run` stops existing development processes for this checkout, builds both binaries, and runs the Ruby migrations before starting the server and a separate development host client through Overmind with `Procfile`. Overmind restarts the development server if it exits and keeps it running if the host client exits. For production, run `make build` followed by `make run-production`; Overmind uses `Procfile.production` to migrate and start the built server. Both read `.env`, and exported variables take precedence. Use `make migrate` to create or migrate `.garden/garden.db` on its own. Garden stores logs, reference images, and worktrees in `.garden/`. Git ignores this directory.
- Set `GARDEN_DATA_DIR` to use another local directory. Relative paths are resolved from the working directory.
- `PORT` changes the port. The default is `8080`.
- Set `GARDEN_CODEX` or `GARDEN_OPENCODE` in the host service environment to override the CLI executable on that host.

## Database migrations

Keep each migration short and focused. Prefer the Rails migration DSL. Use raw SQL when it makes a data change clearer or more efficient. Verify both migration and rollback with populated data.

## Set up AI agents

1. Open **Menu → Settings → Runtimes → New Runtime** and choose the CLI you want to set up. For Codex subscription access, select **Sign in with ChatGPT** as the authentication method and complete device sign-in from the paired host’s page.
2. For OpenCode, paste the shared `opencode.json` in its runtime settings. Garden stores inline credentials in owner-only files and shows references in the editor. Existing OpenCode environment and file references are preserved. You can also use the separate credential form for providers that expose a `/models` endpoint.
3. Create a named agent under the runtime, enter a model ID or choose a host-reported Codex model, enter its prompt, and select its Garden skills. Other installed skills can be referenced by name. Create multiple agents to reuse the same runtime with different settings.
4. Open **Skills** to create a SKILL.md or import a skill from an absolute local folder, including its scripts, references, assets, and agent metadata. List any required project variable names. Queuing an intent pins each selected revision for every retry. **Expose to local Codex** adds a user-level link that follows future edits. Archiving removes the link and keeps queued revisions available.
5. Open the project's **Environment variables** to store a value privately or read it from the registered checkout's `.env`. New variables default to both Codex CLI and OpenCode CLI. Choose a single runtime to restrict a variable. Garden resolves values for each attempt and validates skill requirements when queuing and launching. Standalone Codex sessions use their own environment.

Garden stores managed credential values in owner-only files under its data directory. The web UI shows only credential status.

**Codex Usage** on the **Runtimes** page shows ChatGPT quota windows and 30 days of token usage recorded by Garden from completed Codex turns. When Codex reaches quota, Garden pauses scheduling on that Codex instance and preserves the worktree, session, and remaining attempt budget. Garden rechecks quota before resuming after a reported reset. For holds that require manual release, use **Release Codex queue** after restoring quota.

## Run an intent

1. Use **Choose folder** to register a local Git repository with an initial commit. On Linux, the desktop dialog requires Zenity or KDialog.
2. Enter an outcome, constraints, a check command such as `go test ./...`, a named agent, and an attempt limit. Attach an image if useful. The model, prompt, and skill selection are saved when the intent is queued so retries use the same agent settings.
3. Save a draft or queue the intent. Garden creates a detached worktree from the project's HEAD. It preserves each intent’s server worktree across attempts.
4. Watch output and review the saved checkpoint, acceptance result, Git diff, and checked tree. A successful check applies the verified changes to the registered project checkout without staging or committing them. Garden keeps the intent worktree for review. If checkout changes conflict, resolve them in the project and select **Retry integration** to apply the same verified changes.

Garden backs off before retrying and pauses on stalled work, an explicit agent blocker, or an exhausted budget. Hosts continue active jobs during a server outage and retry delivery of saved results when the server returns. If a host itself stops during an attempt, inspect its checkout and confirm its processes have stopped before choosing **Interrupt attempt** on the host page. Each captured tree is retained under a local Git ref in `refs/garden/snapshots/`.

Run `make test` for the local suite.

## Garden Assistant

Open **Settings → Assistant**. Use **Manage providers** to add an OpenAI-compatible API base URL and optional API key. Select the provider, enter its model ID, and edit the system prompt. Check **Enable assistant**, save, and select **Open assistant**. The endpoint must support streaming Chat Completions and function calls.

Ask “Draft an intent to add an undo button after deleting a note in Project A.” Reopen a saved chat to continue. Search intents by keywords, project or status, inspect their settings and attempts, edit eligible intents, or ask the assistant to queue one. Drafts need an execution agent and an acceptance command before queuing.

Settings → MCP lists Internal MCP and its tools. Enabling the assistant enables Internal MCP. Disable the assistant before disabling Internal MCP.

The same tools and instructions are available to local MCP clients. Set GARDEN_MCP_TOKEN to a private random token before starting Garden to enable POST /mcp on its loopback port. Configure a Streamable HTTP client with that endpoint and an Authorization bearer token. The token grants access to project and agent discovery, intent search and details, draft creation, intent editing and queuing across the workspace.

### Development hosts

Run `make run`. Open Settings → Hosts and generate a pairing token. The displayed command installs a user service (launchd on macOS, systemd on Linux). Build downloads for other platforms with `make host-downloads`. Linux user services need a running user systemd instance. Configure lingering if the worker should stay online after logout.

Enroll the development host once using a pairing token from Settings → Hosts. Use your configured port if it differs from 8080.

    ./bin/garden-host enroll --server http://127.0.0.1:8080 --data .garden/local-host

`make run` starts both the server and garden-host through `Procfile`. The development host uses `.garden/local-host` for its enrollment and private state. After first enrolling it, run `overmind restart host` to start the client.

Enrollment reads one line from stdin, including piped input. Keep the private client directory across restarts. A host uses a revocable bearer credential over HTTPS (HTTP is permitted on loopback). Garden stores only the token digests. Host access grants execution of project code under the client OS account.

In Hosts, enable a runtime and assign a project. Use a local repository path for same-machine testing or a Git SSH URL accessible with the host account's key. The starting commit in Garden's project must be available in that repository. The client shares a bare repository cache per project and creates a separate branch and worktree for every attempt. Set an optional setup command on the project assignment to install dependencies before each run. For Codex subscription access choose “Sign in to Codex”, refresh Hosts, then open the displayed OpenAI link and enter the code. The client's private Codex home retains the session. For API credentials, use Garden's runtime credential settings. Project variables and selected provider credentials travel with the assigned attempt. Provider keys are used by a temporary loopback proxy on the host.

Queue an intent using the enabled agent. Jobs wait for an enabled, ready runtime on an assigned host. Assign each project in Hosts before running its jobs. Each runtime handles one attempt at a time. Multiple instances can run concurrently on the same project. Acceptance runs on the host. Garden records the returned patch and applies verified changes to its project checkout. The client keeps logs and unsuccessful checkouts. It removes successful worktrees after Garden confirms integration or publication. The client automatically retries delivery of a saved result.

Inspect the current database with `sqlite3 .garden/garden.db`. Tables `hosts`, `host_runtimes`, and `host_projects` contain enrollment, capability, and assignment records. Join `attempts.host_id` to `hosts.id` and `attempts.runtime_id` to `host_runtimes.id` for execution history.

On the host page, use Add runtime to create a named instance, then Install and Enable. Install uses npm in a private directory for that instance. You can cancel, retry or reinstall independently. An install times out after five minutes or 30 seconds without a heartbeat. Garden retries transient network failures up to three times. Node and npm must already be on the service account’s PATH. Default instances also detect existing CLI installations. Each Codex instance has its own sign-in and authentication mode. Newly saved runtime provider credentials are encrypted with the private `credential.key` in Garden’s data directory. Keep that file with backups. Previously saved credentials remain readable and are encrypted when saved again.

### Publish verified host attempts to GitHub

In the project’s GitHub publishing settings, select **Use origin and current branch** or save a GitHub repository and pull request target. In **Hosts**, choose **Set up GitHub access** on its project assignment. Add the displayed public key to that repository’s deploy keys with write access. **Verify access** reads the target and creates, checks, and deletes a temporary branch.

Setting up the key opts that host and project into branch publishing. A changed, accepted tree is committed with the intent’s base as its parent. Garden records the SHA before the host pushes. The attempt page shows publication status, retry, and a pull request link. An unchanged tree creates no branch. A retry reuses the commit and rejects a conflicting remote branch. The configured GitHub target and Garden’s local project checkout are left intact for review.

Garden opens a draft PR when the host publishes a verified change. On the intent page, mark the draft ready for review and merge it into the target branch. Configure a GitHub App with repository **Pull requests: Read and write** and **Contents: Read and write** access and install it on the repository. Set the four `GARDEN_GITHUB_*` variables shown in `.env.example`. Subscribe to **Pull request** and **Pull request review** events and set the App webhook URL to your Garden server's HTTPS URL with `/webhooks/github` appended. The webhook secret must match Garden's setting. For local development, click **Check GitHub status** to fetch the linked PR on demand. Garden does not poll GitHub.
