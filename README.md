# mysql-access

An [MCP](https://modelcontextprotocol.io) server that lets an assistant such as Claude Code query your MySQL databases, optionally through an SSH tunnel.

## Quick start

You need Go 1.27.5+, `ssh`, and a MySQL account (read-only recommended).

**1. Build**

```sh
git clone -b mysql-MCP https://github.com/stucle/MiningCoordinationProvider.git mysql-access
cd mysql-access
go build -o mysql-access .
```

**2. Configure**

```sh
mkdir -p ~/.config/mysql
cp mysql.conf.example ~/.config/mysql/mysql.conf
cp config.example.toml config.toml
cp .env.example .env
chmod 600 ~/.config/mysql/mysql.conf config.toml .env
```

Then fill in:

- `~/.config/mysql/mysql.conf`: `user` and `password`.
- `.env`: `TUNNEL_DEV_SSH_HOST` and `TUNNEL_DEV_SSH_USER`.
- `config.toml`: `identity`, the name of your key file in `~/.ssh`.

Connect once with `ssh` first, so the server's host key is in `known_hosts`.
No tunnel? Delete `[alias.dev.tunnel]` from `config.toml` and set `host` and `port` in `mysql.conf`.

**3. Register with Claude Code**

```sh
claude mcp add mysql-access -s user -- "$PWD/mysql-access" --config "$PWD/config.toml"
```

Start a new session, or run `/mcp`, then ask: *"list the databases of dev"*.

## Documentation

[Reference](docs/REFERENCE.md):
[SSH setup](docs/REFERENCE.md#ssh-setup),
[configuration](docs/REFERENCE.md#configuration),
[tools](docs/REFERENCE.md#tools),
[connection logic](docs/REFERENCE.md#how-a-connection-is-made),
[security](docs/REFERENCE.md#security),
[troubleshooting](docs/REFERENCE.md#logs-and-troubleshooting),
[development](docs/REFERENCE.md#development).
