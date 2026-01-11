
## Installation

```bash
go install github.com/zhscn/lsp-pipe@latest
```

## Usage

### 1. Proxy an LSP Server (e.g., gopls)

Create a symlink for target LSP server pointing to `lsp-pipe`:

```bash
ln -s $(which lsp-pipe) ~/.local/bin/gopls
```

When invoked as `gopls`, `lsp-pipe` acts as a transparent proxy.

**Ensure `~/.local/bin` precedes the actual `gopls` binary in your `PATH`.**

### 2. Configuration

Create a `.lsp-pipe.yaml` file in project root:

```yaml
container: "dev-container"
fallback: "local"  # Optional: "local" (default) or "exit"
```

- **`container`**: The name or ID of the Docker container running the LSP server. The project directory must be mounted inside the container (e.g., `docker run -v /home/user/project:/workspace ...`).
- **`fallback`**: Behavior when the configuration file or container is unavailable:
    - `local`: Fall back to the local LSP server (default).
    - `exit`: Terminate with an error.

### 3. Container Setup

The container must also have `lsp-pipe` installed and available in its `PATH`. When running inside a container, `lsp-pipe` serves as the backend that communicates with the actual LSP server and performs path translation.

## How It Works

1. **Initialization**: The editor starts the symlinked `gopls` (which is `lsp-pipe`).
2. **Path Detection**: `lsp-pipe` intercepts the `initialize` request to identify the project root and resolve the corresponding mount point inside the container using Docker metadata.
3. **Config Loading**: It searches for `.lsp-pipe.yaml` at the project root.
4. **Execution**: If a container is configured and active, `lsp-pipe` executes `docker exec <container> lsp-pipe gopls`.
5. **Path Translation**: All file URIs in the LSP stream are translated bi-directionally between host and container paths in real-time.
