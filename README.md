# Starport

WorkFort application deployment runtime and managed PostgreSQL service, in Go.

It runs apps from container images: Nexus runs the components, on a private network
of their own, and Factory keeps the images. The API is `workfort.starport.v1` of
[Proto](https://github.com/Work-Fort/Proto).

Not there yet, and refused in requests: databases, one-shot jobs, ingress,
rollbacks, uninstalling, and the lists. A new revision replaces the old one, but
no route is switched.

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
| `secrets-dir` | | credentials and secrets, see [below](#secrets) |
| `oidc-issuer`, `oidc-audience` | | who issues the tokens of callers, and for whom; without them the API answers `503` |
| `oidc-jwks-url`, `oidc-ca-cert` | | the issuer's keys, if discovery doesn't find them, and its certificate authority |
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

## Set up

What installations may use is decided by an operator, never by a request:

```sh
starport operator apply < operator.json
```

```json
{
  "settings": {
    "factory_url": "https://factory.example", "registry_host": "factory.example",
    "nexus_url": "https://nexus.example", "nexus_credential": "nexus"
  },
  "grants": [{"principal": "user:<sub>", "project_id": "prj_1", "permission": "starport:write"}],
  "secret_grants": [{"principal": "user:<sub>", "ref_id": "sec_tls"}],
  "enrollments": [{
    "id": "enr_wiki", "project_id": "prj_1", "slug": "wiki", "network_cidr": "10.90.1.0/24",
    "pin_prefix": "wiki.", "pin_credential": "wiki-pins", "pull_credential": "pull",
    "secrets": ["sec_tls"]
  }]
}
```

`settings` replaces the settings, `grants` and `secret_grants` replace all of their
kind, and `enrollments` adds or changes those it names. What is left out stays.

An **enrollment** is for one installation: the first that is created with its project
and slug. Without one a request to create it is refused (`403`). Prefixes, networks
and pin credentials of enrollments can't overlap. In Factory, grant

- the principal of `pull_credential` `registry:read`, and
- the principal of `pin_credential` only `registry:pin` with the `pin_prefix`, on each
  repository of the installation. This needs Factory v0.4.0. Never use
  `registry:admin`: Starport can't tell, and doesn't need it.

Nexus pulls the images itself, with its own access to the registry. Its policy must
let Starport's principal run them (`image_scope`).

### Secrets

Starport reads secrets from files, and stores only their IDs:

| Below `secrets-dir` | |
|---|---|
| `credentials/<name>` | Starport's own, as the enrollments and settings name them |
| `secrets/<ref_id>/<version>` | those of apps. Never change the content of a version |

A component gets its secrets as files in `/run/nexus/secrets`, and only there. Both
the caller and the installation need access to a secret. If Nexus loses the files,
Starport checks the installation's access and gives it the same versions again, as
long as it should run that revision. A new version is a new rollout.

## Structure

| Package | |
|---|---|
| `internal/domain` | types, errors and ports; only the standard library |
| `internal/app` | use cases, on the ports |
| `internal/infra/*` | adapters, which don't know each other |
| `internal/config` | bootstrap settings |
| `cmd/starport` | wires them together |

`TestNothingGoesAroundThePorts` enforces this. A new package needs a rule there.

**Requests** are checked in this order: who the caller is and what is allowed now,
the idempotency key, the generation, and the rest. A repeated request gets its first
operation, also when the generation has moved on. Only a stop is accepted while
another operation is under way, and ends that one.

**Reconciliation:** each change of an installation raises its generation, and
records an operation in the same transaction. Every 5 seconds the reconciler goes on
with what is open:

1. Pin the images that run now as rollback, and then the new ones as deployed. If
   Factory refuses, nothing starts.
2. Make the private network and one VM per component, which is only for this
   generation. Only the publishable ports of front components get a port on the host.
3. Start the VMs with their secrets and wait until they are ready.
4. Record the revision as active, and remove the VMs of the one before.

Each VM and pin is recorded before it is made, under a name that stays the same, so
after a restart nothing is made twice or forgotten. Before each change the reconciler
checks that the operation is still wanted. If a rollout fails, the old revision goes
on, and the pins go back to it. The image of a removed component stays pinned for
`rollback_window_hours` (7 days).

An operation that can't go on because something is unavailable, or a secret version
isn't there, is `BLOCKED` and tried again. One that was refused, or whose components
don't become ready, has `FAILED`.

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

The daemon doesn't run it yet: a rollout that asks for an ingress is refused, and
there is no command or API to approve a slot.

## Develop

`mise run ci` runs the linters, the tests and a release build. Tests use
SQLite, and PostgreSQL too if `STARPORT_TEST_POSTGRES_DSN` names a server where
they may create databases. CI always runs both.
