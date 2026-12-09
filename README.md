# bao-exec

`bao-exec` is the single read point for OpenBao values in
[mouriya-devops/homelab-tf#641](https://github.com/mouriya-devops/homelab-tf/issues/641):
Komodo Periphery, GitHub Actions runners and workstation IaC entries run a
command with the fields of one or more KV v2 paths exposed as environment
variables. Docker Swarm deployments instead receive the fields as immutable
Swarm secrets: the deploy command only sees secret names, and containers turn
the mounted secret files back into environment variables. Values never reach
argv, stdout, stderr, a temporary file or a log.

## Usage

```sh
bao-exec run [--path <kv path>...] [--token-env <env var>...] -- <command> [args...]
bao-exec login [--output <path>]
bao-exec swarm-sync --stack <stack> --path <kv path>... [--keys K1,K2] [--env-file <file>] [--prune=true|false] -- <command> [args...]
bao-exec sec2env [--dir <dir>] [--trim-newline=true|false] [--map <file>=<ENV>,...] -- <command> [args...]
```

`bao-exec --help`, `bao-exec swarm-sync --help` and `bao-exec sec2env --help`
(or `-h`) print the usage and exit `0`.

Each `--path` is a KV v2 secret path whose first segment is the mount, for
example `kv/mouriya-s-lab/homelab-apps/runtime`. Every field of the current
version of every path becomes an environment variable with the same name,
overriding a variable of that name already present in the environment. Each
`--token-env` injects the freshly authenticated OpenBao client token into the
named environment variable (for example `VAULT_TOKEN` or `BAO_TOKEN`). At least
one `--path` or `--token-env` is required. The command's exit code is
`bao-exec`'s exit code.

`bao-exec login` authenticates and writes the resulting OpenBao token with
`0600` permissions to `--output`, else `BAO_TOKEN_PATH`, else `~/.vault-token`.

## Docker Swarm

### `swarm-sync`: deploy with Swarm secrets

`swarm-sync` runs on a Swarm manager and wraps the deploy command:

```sh
bao-exec swarm-sync --stack app --path kv/mouriya-s-lab/app/runtime -- \
  docker stack deploy -c compose.yml app
```

| Flag | Meaning |
|---|---|
| `--stack <stack>` | Required. Stack name matching `[A-Za-z0-9][A-Za-z0-9_.-]*`; it prefixes every secret name and labels the secrets for pruning. |
| `--path <kv path>` | Required, repeatable. KV v2 paths read exactly as `bao-exec run` reads them. |
| `--keys K1,K2` | Optional, comma-separated and repeatable. Only these fields become secrets; a listed field missing from the paths is a `field` error. Without `--keys` every field is synced. |
| `--env-file <file>` | `KEY=VALUE` file whose entries are added to the command's environment (default `.env`). |
| `--prune=true\|false` | Remove this stack's outdated secrets after the command exits `0` (default `true`; `--prune false` also works). |

It talks to the Docker Engine over `/var/run/docker.sock`, or the socket named
by `DOCKER_HOST=unix://<path>`; any other `DOCKER_HOST` scheme is a `config`
error. The node must be an active Swarm manager (`LocalNodeState` `active` and
`ControlAvailable`); otherwise it fails with a `docker` error before OpenBao is
contacted, no secret is created and the command does not start.

Every selected field becomes one secret named
`<stack>_<lowercase field name>_<sha8>`, where `<sha8>` is the first 8
lowercase hex digits of the SHA-256 of the value. When that name is longer than
64 characters (the SwarmKit limit) it is folded to
`<first 16 characters of stack>_<sha4>_<first 24 characters of lowercase field name>_<sha8>`,
where `<sha4>` is the first 4 hex digits of the SHA-256 of `<stack>:<field name>`;
folded names are at most 55 characters, stable for the same input and distinct
for different stacks or fields. Each secret carries the labels
`managed-by=bao-exec`, `bao-exec.stack=<stack>`, `bao-exec.key=<field name>` and
`bao-exec.sha8=<sha8>`. Because the name follows the value, an unchanged value
reuses the existing secret (a `409 Conflict` from a concurrent creation counts
as created), and a changed value gets a new secret instead of mutating the
immutable one. Empty values and field names that differ only in case are
rejected as `field` errors.

The command runs with the caller's environment plus:

- `BAO_SEC_<UPPERCASE FIELD NAME>=<secret name>` for every synced field,
  replacing any variable of that name; the values themselves are never exported;
- the entries of the env file that are not already set in the caller's
  environment. `docker stack deploy` does not read `.env` itself, so this is how
  non-secret settings reach compose interpolation. Blank lines, `#` comment
  lines, an `export ` prefix, single- or double-quoted values and `=` inside
  values are supported. A missing default `.env` is skipped; a missing explicit
  `--env-file` or an unparsable line is a `config` error that names the line
  number, not its content.

Reference the names as external secrets in the compose file:

```yaml
services:
  app:
    image: example/app
    command: ["bao-exec", "sec2env", "--", "app"]
    secrets:
      - source: db_password
        target: db_password
secrets:
  db_password:
    external: true
    name: ${BAO_SEC_DB_PASSWORD}
```

The command's exit code is `swarm-sync`'s exit code; a command killed by a
signal yields `128 + signal number`. `SIGINT`, `SIGTERM` and `SIGHUP` are
forwarded to the command. Only after the command exits `0` and with `--prune`
true, the secrets labelled `managed-by=bao-exec` and `bao-exec.stack=<stack>`
whose names are not part of this run are removed. Secrets the Engine reports as
still in use (`409` or an `is in use` response) and secrets already gone
(`404`) are skipped silently; any other removal failure is a `docker` error.
Secrets of other stacks and secrets without the `managed-by=bao-exec` label are
never removed.

### `sec2env`: secret files to environment variables

Inside the container, `sec2env` reads the files Swarm mounts and replaces itself
with the application:

| Flag | Meaning |
|---|---|
| `--dir <dir>` | Directory to read (default `/run/secrets`). |
| `--trim-newline=true\|false` | Strip exactly one trailing `\n` or `\r\n` from each value (default `true`); `false` keeps the content byte for byte. |
| `--map <file>=<ENV>,...` | Optional, comma-separated and repeatable. Names the variable for a file explicitly. |

Every regular file in the directory, including a symbolic link to a regular
file, becomes one variable; subdirectories and other non-regular entries are
skipped. Unless `--map` names it, the variable name is the file name with `a-z`
upper-cased and `-` and `.` replaced by `_`. The variables override inherited
ones of the same name, and the command replaces the `bao-exec` process, so no
intermediate process remains and the values never appear in the service spec.

Failures start nothing and never include file contents:

- `config` — the directory cannot be read, or a `--map` file is missing or not
  a regular file;
- `field` — two files produce the same variable, or a file name does not form a
  valid variable name (name it with `--map`);
- `usage` — a malformed `--map` entry, an invalid variable name in `--map`, the
  same file mapped twice, or no command after `--`.

## Authentication

`BAO_EXEC_AUTH` selects the method:

| `BAO_EXEC_AUTH` | Credentials | Login |
|---|---|---|
| `token` (default) | `BAO_TOKEN`, else the file at `BAO_TOKEN_PATH`, else `~/.vault-token` | none; the token is used directly |
| `keycloak` | `BAO_KC_TOKEN_URL`, `BAO_KC_CLIENT_ID` (or `BAO_KC_CLIENT_ID_FILE`), `BAO_KC_CLIENT_SECRET_FILE`, `BAO_EXEC_ROLE`, optional `BAO_EXEC_AUTH_MOUNT` (default `jwt-keycloak`) | requests a short-lived `client_credentials` access token from Keycloak, then `auth/<mount>/login` |
| `github-actions` | `ACTIONS_ID_TOKEN_REQUEST_URL` / `ACTIONS_ID_TOKEN_REQUEST_TOKEN` (set by GitHub Actions), `BAO_EXEC_ROLE` | requests a JWT with audience `openbao`, then `auth/jwt-github/login` |
| `approle` | `BAO_ROLE_ID_FILE` and `BAO_SECRET_ID_FILE` | `auth/approle/login` |

`BAO_ADDR` is a comma-separated address list. Addresses are tried in order; a
connection failure, a 5xx response or a sealed node moves on to the next one,
while a 4xx response is final because it describes the request or the caller's
credentials.

## Failure behaviour

No command starts unless every requested path was read successfully. Each
failure exits non-zero with a message naming the category and, where relevant,
the path or field name:

- `usage` — unknown subcommand, missing or malformed arguments;
- `config` — required environment or credential file missing or empty, a
  non-`unix://` `DOCKER_HOST`, or an unreadable env file or secrets directory;
- `auth` — login rejected or returned no token;
- `path` — path not found or not permitted;
- `field` — invalid field name, non-string value, the same field in two paths,
  a `--keys` field missing from the paths, or a value Swarm cannot store;
- `addresses` — every address in `BAO_ADDR` unavailable;
- `docker` — the Docker Engine is unreachable, is not an active Swarm manager,
  or rejected a secret list, create or removal;
- `exec` — the command was not found or could not start.

Values and tokens are never included in an error message.

## Install

Fetch the latest release asset for the host platform and verify it against the
published `bao-exec_<version>_checksums.txt`:

```sh
# linux amd64; use bao-exec-darwin-arm64 or bao-exec-linux-arm64 on other hosts
gh release download -R mouriya-devops/bao-exec --pattern 'bao-exec-linux-amd64' --pattern '*checksums*' --dir /tmp/bao-exec
cd /tmp/bao-exec && shasum -a 256 -c *checksums.txt --ignore-missing
install -m 0755 bao-exec-linux-amd64 /usr/local/bin/bao-exec
```

Linux `amd64`, Linux `arm64` and Darwin `arm64` binaries are published
together with the checksum manifest.

## Build and test

```sh
go build -o bin/bao-exec .
go test ./...
```
