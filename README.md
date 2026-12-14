# mysql-access

An [MCP](https://modelcontextprotocol.io) server that lets an assistant such as
Claude Code work with your MySQL databases. Each environment (`dev`, `uat`, ...)
is an **alias** with its own credentials and, optionally, its own SSH tunnel.

It runs over stdio and has two modules:

| Module | Purpose |
|---|---|
| `mysql-gate` | List databases and tables, describe tables, run queries |
| `tunnel` | Open, close and inspect SSH tunnels |

## Requirements

- Go 1.27.5 or newer to build. The built binary does not need Go.
- `ssh` on your `PATH`, if you use tunnels.
- A MySQL account. A read-only account is strongly recommended.

## Quick start

**1. Build**

```sh
git clone -b mysql-MCP https://github.com/stucle/MiningCoordinationProvider.git mysql-access
cd mysql-access
go build -o mysql-access .
```

**2. Store the MySQL credentials**

```sh
mkdir -p ~/.config/mysql
cp mysql.conf.example ~/.config/mysql/mysql.conf
chmod 600 ~/.config/mysql/mysql.conf
```

Fill in `user` and `password`. `database` may stay empty.

**3. Create the configuration**

```sh
cp config.example.toml config.toml
cp .env.example .env
chmod 600 config.toml .env
```

Set `ssh_host` in `config.toml` (or `TUNNEL_DEV_SSH_HOST` in `.env`). The value
may be a `Host` entry from your SSH config or an address. To connect without a
tunnel, delete the `[alias.dev.tunnel]` section and set `host` and `port` in
`mysql.conf`.

SSH runs non-interactively: the server's host key must already be in
`known_hosts`, and a key with a passphrase must be loaded in your SSH agent.
Connect once by hand to check:

```sh
ssh -i ~/.ssh/your-key.pem user@your-server
```

**4. Register with Claude Code**

Use absolute paths.

```sh
claude mcp add mysql-access -s user -- "$PWD/mysql-access" --config "$PWD/config.toml"
```

Start a new session, or run `/mcp`, then ask: *"list the databases of dev"*.

## Configuration

`--config` defaults to `~/.config/mysql-access/config.toml`. `config.toml`,
`.env` and `mysql.conf` must be `chmod 600`, otherwise the server refuses to
start.

### Precedence

1. Process environment variables
2. The `.env` file next to `config.toml` (change it with `env_file`)
3. `config.toml` (tunnel) and `mysql.conf` (database)
4. Built-in defaults

An empty value counts as not set.

### config.toml

| Key | Default | Meaning |
|---|---|---|
| `default_alias` | the only alias | Alias used when a tool call names none. Required with several aliases |
| `modules` | both | `["tunnel", "mysql-gate"]` |
| `env_file` | `.env` | Extra environment file |
| `[tunnel].log_path` | `~/.local/state/mysql-access/tunnel.log` | Tunnel log |
| `[mysql_gate].log_path` | `~/.local/state/mysql-access/mysql-gate.log` | Database log |

Per alias, `[alias.<name>]`:

| Key | Default | Meaning |
|---|---|---|
| `credential_file` | `~/.config/mysql/mysql.conf` | Where the credentials are |
| `credential_prefix` | `mysql.<name>` | Key prefix inside that file |
| `mode` | `read` | `read` or `edit` |

Per tunnel, `[alias.<name>.tunnel]`:

| Key | Default | Meaning |
|---|---|---|
| `ssh_host` | required | SSH server |
| `ssh_user` | from SSH config | SSH login |
| `ssh_config` | `~/.ssh/config` | SSH config file |
| `key_dir` | `~/.ssh` | Folder of the private key |
| `identity` | from SSH config | Key file name inside `key_dir` (mode 0600 or 0400) |
| `local_port` | `3306` | Local port, or `"auto"` |
| `remote_host` | `host` in `mysql.conf`, else `127.0.0.1` | MySQL address seen from the SSH server |
| `remote_port` | `port` in `mysql.conf`, else `3306` | MySQL port |
| `timeout` | `15s` | Time allowed for the tunnel to open |
| `trust_external` | `false` | Allow writes through a port this server did not open |

Relative `log_path`, `credential_file` and `env_file` start at the folder of
`config.toml`. Write `key_dir` and `ssh_config` as absolute or `~/` paths.

### Environment variables

| Variable | Overrides |
|---|---|
| `TUNNEL_<ALIAS>_<FIELD>`, then `TUNNEL_<FIELD>` | `SSH_HOST`, `SSH_USER`, `SSH_CONFIG`, `KEY_DIR`, `IDENTITY`, `LOCAL_PORT`, `REMOTE_HOST`, `REMOTE_PORT`, `TIMEOUT`, `TRUST_EXTERNAL` |
| `MYSQL_<ALIAS>_<FIELD>` | `HOST`, `PORT`, `USER`, `PASSWORD`, `DATABASE` |
| `MCP_MODULES` | `modules`, comma separated |
| `TUNNEL_LOG_PATH`, `MYSQL_GATE_LOG_PATH` | the log paths |

`<ALIAS>` is the alias in capitals, with `-` written as `_`. A variable without
an alias, such as `TUNNEL_SSH_HOST`, applies to every alias and gives all of
them a tunnel.

## Tools

Tools that open or query one datasource use the default alias when `alias` is
omitted. `tunnel_drop`, `tunnel_status`, `tunnel_log` and `db_close` then act on
all aliases.

| Tool | Arguments | What it does |
|---|---|---|
| `list_aliases` | | Aliases, their mode and tunnel state |
| `list_databases` | `alias` | Databases and their size |
| `list_tables` | `alias`, `database` | Tables and views |
| `describe_table` | `table`, `alias`, `database` | Columns and primary keys |
| `read_query` | `query`, `alias`, `database`, `limit` | `SELECT`, `WITH`, `SHOW`, `DESCRIBE`, `EXPLAIN` |
| `execute_query` | `query`, `alias`, `database` | Writes. Listed only if some alias has `mode = "edit"` |
| `tunnel_enable` | `alias` | Open a tunnel without querying |
| `tunnel_status` | `alias` | State (`open`, `external`, `closed`, `direct`), port, PID, last error |
| `tunnel_log` | `alias`, `lines` | Latest tunnel log lines |
| `db_close` | `alias` | Close database connections |
| `tunnel_drop` | `alias` | Close a tunnel |
| `shutdown` | | Stop the server |

`list_tables` and `describe_table` need `database` when the alias has no default
one. `read_query` returns 100 rows by default and 500 at most, and rejects
results with two columns of the same name. Reads time out after 15 seconds,
writes after 20.

### Three levels of shutdown

| Level | Tool | Closes |
|---|---|---|
| 1 | `shutdown` | Database connections, all tunnels, the server process |
| 2 | `tunnel_drop` | The alias's database connections, then its tunnel |
| 3 | `db_close` | Database connections only |

Only tunnels opened by this server are ever closed.

## How a connection is made

For an alias with a tunnel:

1. If this server already has a tunnel for it, log in through it. After a
   network failure, reopen it once.
2. Otherwise, if `local_port` is free, open a tunnel there.
3. If the port is busy, try to log in to MySQL through it. On success, use it
   (`via: external`).
4. If that login fails, open a tunnel on a free port.

A port held by another alias's tunnel is never reused. Each result says which
route was used.

## Security

- Keep passwords in private files or environment variables, never in the
  repository. Git ignores `config.toml`, `.env`, `mysql.conf`, `*.pem` and
  `*.log`.
- Aliases are read-only unless set to `edit`. `read_query` checks the statement
  and runs it in a `READ ONLY` transaction.
- Do not add `execute_query` to your client's allow-list: that list matches tool
  names, not aliases.
- When the local port is busy, the server sends a MySQL login to whatever
  listens there. Give each alias its own `local_port`, or use `"auto"`.
- Logs never contain passwords, query text or MySQL error messages. They do
  contain server addresses.

## Logs and troubleshooting

Logs are `key=value` lines, written to the log files and to stderr. They are not
rotated. Startup errors appear on stderr only, so run the binary by hand to see
them, and press Ctrl-C to stop it:

```sh
./mysql-access --config "$PWD/config.toml"
```

| Message | Cause and fix |
|---|---|
| `group/other must have no access` | Run `chmod 600` on the file named |
| `unknown keys` | A key in `config.toml` is misspelled |
| `Host key verification failed` | Connect once with `ssh` to record the host key |
| `Permission denied (publickey)` | Check `ssh_user`, `key_dir` and `identity` |
| `ssh exited before the tunnel was ready` | See `tunnel_log` |
| `no database configured` | Pass `database`, or set it in `mysql.conf` |

## Development

```sh
go test -race ./...
```

| Folder | Content |
|---|---|
| `internal/config` | `config.toml`, `.env`, `mysql.conf` |
| `internal/logx` | Loggers |
| `internal/mcp` | JSON-RPC over stdio |
| `internal/tunnel` | SSH processes and tunnel tools |
| `internal/mysqlgate` | Connections, query checks, database tools |
