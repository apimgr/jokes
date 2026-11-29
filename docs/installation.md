# Installation

## Release binaries

Download the server or `jokes-cli` binary from [GitHub Releases](https://github.com/apimgr/jokes/releases/latest). Each release targets all eight OS/architecture pairs below. Windows artifacts use `.exe`; the other platforms do not.

| OS | Architecture | Server binary | CLI binary |
|---|---|---|---|
| Linux | amd64 | `jokes-linux-amd64` | `jokes-cli-linux-amd64` |
| Linux | arm64 | `jokes-linux-arm64` | `jokes-cli-linux-arm64` |
| macOS | Intel (amd64) | `jokes-darwin-amd64` | `jokes-cli-darwin-amd64` |
| macOS | Apple Silicon (arm64) | `jokes-darwin-arm64` | `jokes-cli-darwin-arm64` |
| Windows | amd64 | `jokes-windows-amd64.exe` | `jokes-cli-windows-amd64.exe` |
| Windows | arm64 | `jokes-windows-arm64.exe` | `jokes-cli-windows-arm64.exe` |
| FreeBSD | amd64 | `jokes-freebsd-amd64` | `jokes-cli-freebsd-amd64` |
| FreeBSD | arm64 | `jokes-freebsd-arm64` | `jokes-cli-freebsd-arm64` |

For Linux amd64:

```bash
curl -q -LSsf -o jokes https://github.com/apimgr/jokes/releases/latest/download/jokes-linux-amd64
chmod +x jokes
sudo install -m 0755 jokes /usr/local/bin/jokes
jokes --help
jokes --shell completions bash > ~/.local/share/bash-completion/completions/jokes
```

For macOS, download the matching Darwin artifact from the matrix, then install it and clear the quarantine attribute:

```bash
chmod +x jokes
sudo install -m 0755 jokes /usr/local/bin/jokes
xattr -d com.apple.quarantine /usr/local/bin/jokes 2>/dev/null || true
```

For FreeBSD, download the matching artifact, then use `chmod +x jokes` and install it in a directory on your `PATH`. On Windows, download the matching `.exe` and add its directory to `%PATH%`.

## Repository installer scripts

The repository also contains `scripts/install.sh`, which delegates installation to `scripts/linux.sh` or `scripts/macos.sh`. Run it from a complete repository checkout; it resolves the checkout from the script path, so the current working directory does not need to be the repository root. It finds the built binary under `$PROJECT_TMP_DIR/go/bin/` and bundled data in `src/data/`:

```bash
sudo bash scripts/install.sh
```

Linux installation requires root and installs a systemd service. The macOS script installs a LaunchDaemon and invokes `sudo` for privileged operations. Both scripts support amd64 and arm64 builds. FreeBSD and OpenBSD are detected by the wrapper but are not installed by these scripts; use a release binary and configure the native service manager separately. The installer has no command-line options and expects an already-built binary in `$PROJECT_TMP_DIR/go/bin/` or at the repository root.

## Docker Compose

Review [docker/docker-compose.yml](https://github.com/apimgr/jokes/blob/main/docker/docker-compose.yml), then run:

```bash
curl -q -LSsf -o docker-compose.yml https://raw.githubusercontent.com/apimgr/jokes/main/docker/docker-compose.yml
docker compose up -d
```

The compose configuration publishes the service on `172.17.0.1:64580` and defines its persistent mounts. Adjust these for your machine before deployment.

## Run from source

See [Development](development.md) for the containerized build workflow. Start the resulting server binary with `jokes --help` to review options.

Manual starts run in the foreground by default. Use `jokes --daemon` or set `server.daemonize: true` in `server.yml` to detach on supported Unix systems; service-managed and container starts stay in the foreground. This is a startup-only setting and requires a restart to change. Windows reports that daemon mode is unavailable and continues in the foreground.

## Native service management

The server includes service install, disable, uninstall, start, stop, restart, reload, and help commands. `--service=--disable` stops the service and removes its boot activation while retaining the service definition and application data. `--service=--help` also reports the detected manager's current state. On a supported operating system, run the server binary with the appropriate `--service` command; for example:

```bash
sudo jokes --service=--install
sudo jokes --service=start
sudo jokes --service=stop
sudo jokes --service=--uninstall
```

The service manager is detected from the operating system. The server has installers for systemd, OpenRC, SysVinit, runit, s6, launchd, Windows services, and BSD rc. The repository installer scripts cover only systemd on Linux and LaunchDaemons on macOS; use the server binary's `--service` commands for the other supported managers. A non-root Linux systemd install creates a systemd user service; a non-root macOS install creates a LaunchAgent. User service installation is supported only for those two managers. Review the generated service definition and its user, paths, and environment before starting it. Containers should use the supplied Docker image or Compose configuration instead of installing an operating-system service.

Explicit service-management commands check whether the process is already elevated before requesting privileges. Unix systems use an available configured `sudo` or `doas` method, with graphical `pkexec` on Linux and the native administrator prompt on macOS where available. A Linux `su` fallback is attempted only in an interactive terminal after the operator accepts the operation. When escalation is unavailable or declined during installation, Linux and macOS can install their supported user-level service; managing an installed system service requires administrator privileges. Ordinary server startup does not request elevation.

On Windows, open an elevated PowerShell, change to the directory containing the downloaded server executable, and install the automatic service:

```powershell
./jokes-windows-amd64.exe --service=--install
```

Use the matching arm64 executable when appropriate. The installer places the executable under `C:\Program Files\apimgr\jokes\`, configures the Windows virtual service account and restart recovery, grants that account access to its data directory under `C:\ProgramData\apimgr\jokes`, and starts the service. Run service install, lifecycle, or removal commands from an elevated shell. To remove the service, run `./jokes-windows-amd64.exe --service=--uninstall` before manually removing the installed binary.

On Linux, a root or system-service start applies any verified staged update before other root setup, creates or reuses the dedicated `jokes` system user and group, and prepares and assigns the runtime directories. General system directories use mode `0755`; private configuration, asset, SSL, Tor, I2P, and security trees use directory mode `0700` and file mode `0600`. It reads only the listener and daemon/PID settings needed for startup, and daemonizes before binding. It binds privileged listener sockets while still root, verifies runtime and backup directory access as the service account, then drops and verifies privileges. Logging is opened first; unless disabled, container-managed, or on Windows, the server then checks for a matching live PID, removes stale entries, and writes its own PID file before loading full configuration. Tor, I2P, the database, and the scheduler start afterward as the service account. The service manager starts the binary as root so the binary can complete that setup itself. Uninstall asks for confirmation, stops and removes the service, deletes application data and a server-created account, and leaves the installed binary in place for manual removal.

Elevated macOS LaunchDaemon starts create or reuse the hidden `jokes` account with `dscl` in UID/GID range 200–399; FreeBSD system-service starts use `pw` in range 200–899. Both prepare and assign their platform runtime paths, bind privileged ports before dropping to `jokes`, then initialize logs, PID, and full configuration as that service account. Manual non-root starts remain under the invoking user and require ports 1024 or higher.
