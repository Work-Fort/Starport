# Starport

WorkFort application deployment runtime and managed PostgreSQL service, in Go.

This is the foundation: the daemon, its database, and the reconciliation of
durable operations. It can't run applications yet. There is no API for
installations, and the reconciler isn't started until there is a runtime adapter.

## Run

```sh
mise run build:dev
build/starport daemon
curl http://127.0.0.1:17500/v1/health   # {"ok":true}
```

| Setting | Default | |
|---|---|---|
| `bind`, `port` | `127.0.0.1`, `17500` | where to listen |
| `db` | `$XDG_STATE_HOME/starport/starport.db` | SQLite file, or a `postgres://` URL |
| `log-level` | `info` | `debug`, `info`, `warn` or `error` |
| `config` | `$XDG_CONFIG_HOME/starport/config.yaml` | YAML file with the settings above |

Each is a flag of `starport daemon`, an environment variable (`--log-level` is
`STARPORT_LOG_LEVEL`) or a key of the config file, in that order of precedence.
Put a database URL with a password in the environment or the file, since other
users can see the command line. These are only what is needed to start: all
other state belongs in the database.

`/v1/health` answers `200`, or `503` if the database doesn't. `/ui/health` is the
service manifest for Pylon: `267` means healthy, without a UI. Neither needs a
sign-in. On `SIGTERM` the daemon gives requests 10 seconds to finish, and then
closes the database.

## Structure

| Package | |
|---|---|
| `internal/domain` | types, errors and ports; only the standard library |
| `internal/app` | use cases, on the ports |
| `internal/infra/*` | adapters, which don't know each other |
| `internal/config` | bootstrap settings |
| `cmd/starport` | wires them together |

`TestNothingGoesAroundThePorts` enforces this. A new package needs a rule there.

**Reconciliation:** each change of an installation raises its generation, and
records an operation in the same transaction. The reconciler applies pending
operations to the runtime and records what was reached. After a restart it asks
the runtime first, so nothing is made twice. A result for an older generation is
refused.

**Ingress:** an operator approves an ingress slot for an installation: one Pylon
route and endpoint, the host, the exact private HTTPS listener, the access policy
and the addresses that Pylon connects from. A release only names the slot.
`app.Ingress` moves the slot's endpoint to a revision and never changes the route:

- It reads route and endpoint before and after each change, and reports `bound`
  only after both were read and fit. The node must publish the revision to Pylon
  alone, on IPv4 and IPv6.
- If they don't fit what is served now, it withdraws the endpoint instead of
  pointing it back. It writes nothing over an operator's disable, a target it
  doesn't know or a newer generation.
- Each change is recorded before it is sent. If the answer is lost, whoever comes
  next, also a newer generation, makes a change of its own first, so that Pylon
  refuses the lost one if it arrives late.
- If Pylon gives no answer the binding is `unavailable`: try again. That and
  `mismatch` don't prove that nothing is served.

The daemon doesn't run it yet, as there are no rollouts, and there is no command
or API to approve a slot.

## Develop

`mise run ci` runs the linters, the tests and a release build. Tests use
SQLite, and PostgreSQL too if `STARPORT_TEST_POSTGRES_DSN` names a server where
they may create databases. CI always runs both.
