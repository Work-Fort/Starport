# Starport

WorkFort application deployment runtime and managed PostgreSQL service, in Go.

It runs apps from container images: Nexus runs the components, on a private network
of their own, and Factory keeps the images. On a single host without Nexus, a local
[Docker or Podman](#docker-or-podman) can run them instead. The API is `workfort.starport.v1` of
[Proto](https://github.com/Work-Fort/Proto).

An installation has components, and may have one private PostgreSQL database, a
migration before each switch of revisions, and routes in Pylon.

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
| `runtime` | `nexus` | what runs apps: `nexus`, or `container` for a local [Docker or Podman](#docker-or-podman) |
| `container-engine` | | `unix://` and the path of the engine's socket; without it `DOCKER_HOST` counts, or the first socket that answers |
| `container-registry-credential` | | name of the [credential](#secrets), `<user>:<password>`, that the engine pulls images with; without it it pulls as nobody |
| `oidc-issuer`, `oidc-audience` | | who issues the tokens of callers, and for whom; without them the API answers `503` |
| `oidc-jwks-url`, `oidc-ca-cert` | | the issuer's keys, if discovery doesn't find them, and its certificate authority |
| `oidc-extra-issuers` | | [more issuers](#more-issuers), whose callers are kept apart from those of `oidc-issuer` |
| `mtls-addr` | | a second address, `host:port`, for callers with a [client certificate](#client-certificates) |
| `mtls-cert`, `mtls-key` | | PEM files with the server certificate of that listener and its key |
| `mtls-client-ca` | | PEM file with the certificate authorities of the callers; no others are trusted |
| `mtls-san-suffix` | | domain of the callers' names, such as `agents.example` |
| `upstream-ca-url` | | the step-ca that issues [certificates for apps](#certificates-for-apps); without it none are |
| `upstream-ca-provisioner` | | the name of its X5C provisioner |
| `upstream-ca-root` | | PEM file with the only roots trusted for that CA and for what it issues |
| `upstream-ca-x5c-cert`, `upstream-ca-x5c-key` | | PEM files with the certificate that the provisioner knows Starport by, the leaf first, and its key, of mode `0400` or `0600` |
| `upstream-ca-dns-suffix` | | domain of the names of apps, such as `apps.example` |
| `upstream-tls-node-identities` | | the nodes that may ask for certificates: `<node ID>=<name>`, with the name of the node's client certificate; repeat it or separate them with commas |
| `log-level` | `info` | `debug`, `info`, `warn` or `error` |
| `config` | `$XDG_CONFIG_HOME/starport/config.yaml` | YAML file with the settings above |

Each is a flag of `starport daemon`, an environment variable (`--log-level` is
`STARPORT_LOG_LEVEL`) or a key of the config file, in that order of precedence.
Put a database URL with a password in the environment or the file, since other
users can see the command line. These are only what is needed to start: all
other state belongs in the database.

`/v1/health` answers `200`, or `503` if the database doesn't. `/ui/health` is the
service manifest for Pylon: `200` with the hash of the [web UI](#web-ui), or `267` from
a binary that was built without it. Neither needs a sign-in. On `SIGTERM` the daemon gives requests 10 seconds to finish, and then
closes the database.

### Docker or Podman

With `runtime` set to `container`, the components run as containers of the engine on this
host, and the API stays the same. `nexus_url` and `nexus_credential` can then be left out of
the settings. Choose before the first installation: they don't move from one runtime to the
other.

- **The socket stays with Starport.** Whoever has it controls the host, so it is never mounted
  into a container, nor is any other path of the host. Only a local socket is accepted.
- **Only what is Starport's:** all its containers, networks and volumes have labels that begin
  with `starport.`. It changes and removes nothing without them, even if the name fits, so other
  things on the same engine are safe from it.
- **Networks:** each installation has an internal network of its own. Before a start, Starport
  refuses it if it isn't exactly as it was made or has a member that doesn't belong there. A front
  component is also on a second network, `<network>-edge`, without a way to the internet, since
  engines publish no port of a container that only is on an internal one. Unlike on Nexus,
  containers may still reach services of the host that listen on all of its addresses.
- **Ports** of front components are published on `127.0.0.1` alone. The engine picks the port with
  each start: `docker port <container>` says which.
- **Secrets** are files on a volume of the unit, which it can only read, with the mode and owner
  that the release gives them. They are in no variable, label or command line. The volume goes
  with the unit, but until then its content is on the disk of the engine.
- **Variables** can't be changed in a container, so Starport replaces a stopped one, with the same
  name and address. What it wrote to its own file system is lost then, as with each rollout.

Managed databases, backups, jobs, ingress and certificates for apps need Nexus. A release that
asks for one is refused with `400`, and the daemon doesn't start with `upstream-ca-url`.

### More issuers

`oidc-extra-issuers` names more issuers of tokens, for example one for testers or for short-lived
workers. It needs `oidc-issuer`. It is a list in the config file, or the same list as JSON in
`STARPORT_OIDC_EXTRA_ISSUERS` or `--oidc-extra-issuers`:

```yaml
oidc-extra-issuers:
  - issuer: https://testers.example
    audiences: [starport]
    namespace: testers
    jwks_url: https://testers.example/keys  # optional: else found by discovery
    ca_cert: /etc/starport/testers-ca.pem   # optional
```

The caller is `oidc:<namespace>:<sub>`. That of `oidc-issuer` stays `user:<sub>`, so neither can
pass for the other, whatever is in the subject. A namespace has only `a-z`, `0-9` and `-`, and
doesn't begin with `-`. The daemon doesn't start if two entries have the same issuer or
namespace, or if one has a field that it doesn't know.

- **Never give a namespace to another issuer while grants name it.** They would then count for
  whoever has the same subject there. Remove the `grants` and `secret_grants` of the namespace
  first, or choose a new one.
- **Each issuer is on its own.** The `iss` of a token says which one checks it, and only with its own
  keys and authorities. The keys are only in memory. If an issuer can't be reached, callers of
  the others don't notice.
- **Nobody may do anything without a grant,** nor use a secret without a `secret_grants` entry.

### Client certificates

With `mtls-addr` the daemon also listens there, for callers that have a certificate
instead of a token. The five `mtls-*` settings are only valid together. Both listeners
serve the same API, but each knows its callers in one way only: the first takes tokens
and never certificates, the second certificates and never tokens. The second also works
without `oidc-issuer`. No header can name a caller, so nothing that ends TLS may be in
between.

The caller is `mtls:<name>`, by the DNS SAN `<name>.<mtls-san-suffix>` of the certificate,
in lower case. The name is one label. Other SANs and the common name don't count. The
answer is `401` if there is no such SAN, if there are several with different names, or if
the certificate isn't explicitly for client authentication. Without a valid certificate
of `mtls-client-ca` there is no connection at all, so health checks there need one too.

The files are read again when they change, without a restart. If they can't be used the
daemon warns and goes on with the last ones, but it doesn't start without good ones.
New authorities count for new connections.

### Certificates for apps

With an `upstream-ca-*` setting the front component of an app can have a certificate, by
which Pylon knows that it reaches the right one. This is off by default. The seven
settings are only valid together, and with the `mtls-*` ones. The files are read for each
use, so new ones need no restart.

The key is made by the Nexus node, on a drive of its own that never leaves the node.
Starport never has it. It gives the node a token for one enrollment, and the node sends a
signing request to the listener for client certificates:

```
POST /api/v1/internal/upstream-tls/enrollments/{enrollment_id}/sign
POST /api/v1/internal/upstream-tls/enrollments/{enrollment_id}/renew
```

Nobody but the nodes in `upstream-tls-node-identities` may call these, and no node for
another. Starport signs only what it enrolled itself: this node, drive and name, for a
generation that is active. The token counts once. Whoever repeats a request gets the same
certificate; the same token or serial with another key is refused. Once an enrollment is
retired, nothing is given out for it any more, not even what was issued before.

The CA's template must issue exactly the one DNS name, for server authentication
alone. Starport checks that, the key, the chain and the dates of all that it gets, and
takes nothing else. If the CA gives no clear answer, it may have issued a certificate. The
answer is then `UNKNOWN_OUTCOME`, and nothing else is signed for that request. A rollout
that waits for it fails after 10 minutes, and the next one enrolls anew. If it was a
renewal, roll out again before the present certificate ends.

## Set up

What installations may use is decided by an operator, never by a request:

```sh
starport operator apply < operator.json
```

```json
{
  "settings": {
    "factory_url": "https://factory.example", "registry_host": "factory.example",
    "nexus_url": "https://nexus.example", "nexus_credential": "nexus",
    "pylon_url": "https://pylon.example", "nodes": {"node_1": "https://nexus.example"},
    "peer_credential": "peer", "peer_ca": "peer-ca"
  },
  "grants": [{"principal": "user:<sub>", "project_id": "prj_1", "permission": "starport:write"}],
  "secret_grants": [{"principal": "user:<sub>", "ref_id": "sec_tls"}],
  "enrollments": [{
    "id": "enr_wiki", "project_id": "prj_1", "slug": "wiki", "network_cidr": "10.90.1.0/24",
    "pin_prefix": "wiki.", "pin_credential": "wiki-pins", "pull_credential": "pull",
    "secrets": ["sec_tls", "sec_db"], "restore_cidr": "10.90.2.0/24",
    "ingress_slots": [{
      "name": "main", "endpoint_source": "starport", "pylon_route_id": "rt_1", "pylon_endpoint_id": "ep_1",
      "host": "wiki.example", "access": {"mode": "open", "policy_ref": "pol_wiki"},
      "listener": {"scope": "private", "address": "10.0.0.5", "protocol": "https", "port": 443},
      "proxy_sources": ["10.0.0.5"]
    }],
    "jobs": [{
      "purpose": "pre_switch_migration", "network": "10.90.1.0/24",
      "image": {"repository": "repo_migrate", "digest": "sha256:<digest>"},
      "secrets": [{"ref_id": "sec_db", "version": "v1"}]
    }]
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

Only an app with a database, an ingress, jobs or images to import needs the rest:

| | |
|---|---|
| `push_credential` | what [imports](#import-images) are pushed to Factory with. Its principal needs `registry:read` and `registry:write` on each repository that may be imported to, and nothing else. No other enrollment can have it, and it can't be the pin or pull credential |
| `restore_cidr` | a second private network, where a restored database is checked |
| `ingress_slots` | the routes and endpoints it may use. `access.mode` is `open` or `authenticated`, `proxy_sources` are the addresses that Pylon connects from |
| `jobs` | images that may run once, with the exact secret versions. `purpose` is `pre_switch_migration`, `ad_hoc_bootstrap` or `ad_hoc_maintenance`, and `network` is the `network_cidr` |
| `pylon_url`, `nodes` | where Pylon is, and Nexus on each node by the node's ID |
| `pylon_instances` | every Pylon that serves the routes, if there are several. Name each itself, not a load balancer: Starport reads the routes from all of them |
| `peer_credential`, `peer_ca` | the client certificate with its key that Starport shows Pylon and the nodes, and the certificate authority of theirs |

In Pylon, make the route and an endpoint without an address. The endpoint's `source`
is the slot's `endpoint_source`, and its `source_ref` is the ID of the installation.
That is only known once the installation is there: create it without the ingress, set
`source_ref`, and roll out the release with the ingress.

For a [certificate](#certificates-for-apps), an ingress slot also has:

| | |
|---|---|
| `upstream_tls_server_name` | the full DNS name that the app proves, in lower case: one label below `upstream-ca-dns-suffix` that says nothing about the app, and that no other slot has |
| `upstream_tls_ca_source` | `internal`, for a certificate from the CA above, or `system` if the app has one of a public CA itself |
| `upstream_tls_issuer_profile` | the issuer profile of Nexus that calls this Starport. Needed with `internal`; there is no default |

- Give the route the same `tls_server_name` and `tls_ca_source`, and the protocol HTTPS.
- `nodes` must have the URL of the node that runs the app, since Nexus doesn't pass on
  calls about drives.
- Starport connects to the app before it gets traffic, so the node must admit
  Starport's address. It admits none but the `proxy_sources`, so Starport has to connect
  from one of those.
- Nexus gives the key the mode `0600` and its own user, so the app needs an entrypoint that
  can read it.
- The slot's front port must be `https`. Roll out again after a change of these fields.

<a id="public-ingress"></a>
An ingress slot is private. For an app that the public may reach, an operator sets its
`visibility` to `external_public`; without it, it is `internal_private`.

- Whoever rolls out or rolls back to a release with a public ingress needs
  `starport:publish_external` as well as `starport:write`. No other permission includes it.
- The `visibility` of the ingress in the release must be that of the slot, in both
  directions. Otherwise the request is refused (`422`). A release without one is private.
- After a change of the slot's `visibility`, traffic is withdrawn until a release with the same one
  is rolled out.
- All else about the slot stays as it is. Its listener is private, with HTTPS: the public
  comes through an edge proxy or a tunnel that leads there, which Starport doesn't set up.

A `principal` is `user:<sub>`, the subject of a token of `oidc-issuer`, `oidc:<namespace>:<sub>`,
that of one of [another issuer](#more-issuers), or `mtls:<name>`, the name in a client
certificate. A document with any other is refused.

The grants are `starport:read`, `starport:write` and `starport:admin`, of which each
includes the one before, and on their own `starport:run_job` for ad hoc jobs and
`starport:publish_external` to ask for a [public ingress](#public-ingress).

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

## Command line

These commands show and change what the [web UI](#web-ui) does, in a Starport that runs:

```sh
export STARPORT_URL=https://starport.example STARPORT_TOKEN_FILE=token
starport projects list
starport installations list --project prj_1
starport installations status --project prj_1 spi_1
starport revisions rollout --project prj_1 spi_1 --file release.json
```

| Command | |
|---|---|
| `projects list` | the projects that you may read, and your permissions |
| `installations list`, `get`, `status`, `advisories` | `list --include-uninstalled` also has those that were uninstalled |
| `revisions list`, `get` | |
| `operations list`, `get` | |
| `database backups` | |
| `jobs list`, `get` | |
| `catalog search`, `show`, and `install` | [apps from a catalog](#apps-from-a-catalog) |

All but `projects` and `catalog` need `--project <id>`. After it come the ID of the installation, except
for `installations list`, and for the other `get` commands the ID of the entry. Lists have
`--page-size` and `--page-token`; if there is another page, its token is on standard error.

| Flag | Environment | |
|---|---|---|
| `--url` | `STARPORT_URL` | address of Starport, by default `http://127.0.0.1:17500` |
| `--token-file` | `STARPORT_TOKEN_FILE` | file with a bearer token |
| `--client-cert`, `--client-key` | `STARPORT_CLIENT_CERT`, `STARPORT_CLIENT_KEY` | PEM files with a [client certificate](#client-certificates) and its key, for the address of `mtls-addr` |
| `--ca-cert` | `STARPORT_CA_CERT` | PEM file with the certificate authorities to trust instead of the system's |
| `--json` | | print the answer of the API as it is, for scripts |

If something goes wrong the exit code is `1`, and standard error has the reason.

### Changes

Each needs a permission, and `run_job` needs `read` besides.

| Command | Permission | |
|---|---|---|
| `installations create --file <file>` | `write` | without the ID of an installation. `--slug` and `--name` replace those of the file |
| `installations start`, `stop` | `write` | |
| `installations uninstall --confirm <slug>` | `admin` | for good; the database is kept. Nothing is sent if the slug is another one |
| `revisions rollout --file <file>` | `write` | |
| `revisions rollback --revision <id>` | `write` | |
| `database backup` | `write` | |
| `database restore --backup <id> --target-name <name>` | `admin` | `--target-storage-gib` can only be the size of the present drive so far, which is the default |
| `database rotate-credentials --credential-version <version>` | `admin` | |
| `jobs run --file <file>` | `run_job` | `--purpose` replaces that of the file: `ad_hoc_bootstrap` or `ad_hoc_maintenance` |

The file is JSON, or `-` for standard input. It has the release or the job itself, or the
request of the API with it: `{"slug": …, "display_name": …, "release": …}`,
`{"release": …}` or `{"purpose": …, "job": …}`.

The answer is the operation that was accepted, not its end. `operations get` shows how it
goes.

| Flag | |
|---|---|
| `--expected-generation` | refuse the change if the installation is at another generation. Without it the command reads the present one |
| `--idempotency-key` | by default a new UUID. A change with the same key and generation happens only once |

If no clear answer comes, the error has both flags for sending the same change again.

### Apps from a catalog

`install` makes an installation of an app in an Armory catalog, and `catalog` finds one:

```sh
export STARPORT_PYLON_URL=https://pylon.example
starport catalog search wiki
starport catalog show org-wiki
starport install org-wiki --project prj_1 --image-repo img_1 --platform linux/amd64 \
  --env ISSUER=https://id.example \
  --secret-file filename=key,ref_id=sec_wiki,version=v1,uid=1000,for=SIGNING_KEY --wait
```

The command reads the catalog, and sends Starport the request of the API with the digests of
the entry and of the image. It never has the image itself: Starport [copies it](#import-images).

| Flag | Environment | |
|---|---|---|
| `--pylon-url` | `STARPORT_PYLON_URL` | the Fort's Pylon, which lists the catalogs that the Fort approves. It gets the same credentials as Starport |
| `--catalog-id` | `STARPORT_CATALOG_ID` | which of them, if several have the app |
| `--catalog-url` | `STARPORT_CATALOG_URL` | the catalog itself. Without `--pylon-url`, `install` needs `--catalog-id` too. A catalog gets no credentials |

There is no default catalog. One at an `http://` address works, with a warning. `catalog`
doesn't call Starport, so it has no `--url`. With `--json`, `catalog search` prints
`{"apps": [{"catalog_id", "catalog_url", "app"}]}`, and `catalog show` one of these; `app`
is the entry as in the catalog.

| Flag of `install` | |
|---|---|
| `--image-repo` | needed: the ID of the repository in Factory that the image goes to |
| `--platform` | needed if the app has images for several: that of the Fort's nodes |
| `--slug`, `--display-name` | by default the name and the label of the app. The slug needs an [enrollment](#set-up) |
| `--env NAME=value` | a variable. Defaults of the catalog count, except those with a `${WORKFORT_…}` in them, which need a value |
| `--secret-file` | a secret version as a file, with `filename`, `ref_id` and `version`, and if needed `mode` (octal), `uid` and `gid`. `for=NAME` says that it stands for the secret variable `NAME`: the app gets its path in `NAME_FILE`, so it must be able to read that |
| `--image-digest` | refuse if the catalog has another image than this one by now |
| `--cores`, `--memory-mib` | by default 1 and 512 |
| `--idempotency-key` | as [above](#changes): the same command with the same key gives the same operation |
| `--wait` | wait until the operation has succeeded and all components are healthy, for at most `--wait-timeout` (10 minutes). If that fails, so does the command |

What is missing is an error that lists all of it, and nothing is sent. So is what Starport
can't give an app: a volume for its data, or a directory of the host. A secret is never
taken from `--env`, since everyone who may read the installation can read variables.

Without `--wait` the answer is the operation that was accepted. The app doesn't run yet then.
With `--wait` the ID of the operation is on standard error at once, and `--json` prints
`{"operation", "status"}` in the end. The installation has no ingress; a rollout adds it.

`catalog show` has the result of the app's security check. While its catalog pauses new installs
because of a serious problem, `install` is refused. `installations advisories` shows the known
[problems](#security) of what is installed.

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
the idempotency key, whether the installation is uninstalled, the generation, and the
rest. A repeated request gets its first
operation, also when the generation has moved on. Only a stop or an uninstall is accepted
while another operation is under way, and ends that one. While a restore, rotation,
backup or ad hoc job is under way, nothing else is.

<a id="import-images"></a>
**Imports:** `artifact_imports` of a new installation or a rollout names images that an
Armory catalog delivers, and the Factory repositories they go to. Starport copies them
there before it pins or starts anything. A `catalog_source` copies nothing: it says where a
release came from, for the [security advisories](#security). Without one it is taken from the imports.

- The catalog must be one that Pylon lists at `GET /api/catalog-sources`, so `pylon_url`
  is needed. Any other is refused (`403`), and if Pylon gives no answer nothing is
  accepted (`503`). There is no list of catalogs in Starport.
- Requests can't name an address. Starport reads it from the catalog, uses HTTPS with the
  certificate authorities of the system, and sends no credentials there.
- The size and digest of each object are checked. Manifests, configs and the first 8 MiB of
  layers that fit are checked before anything is uploaded; larger layers on their way to
  Factory, which never gets all of one that is wrong. No manifest is uploaded before all
  blobs of all images are there, so a wrong layer can leave other blobs, but no image.
  Factory only gets the blobs that it doesn't have, and the manifest byte for byte. The
  registry of the publisher isn't used.
- An import goes on after a restart. If an image isn't the one that was asked for, the
  operation fails, and its error names the `field`.
- Nothing is written to disk. At most two operations copy images at once.

<a id="security"></a>
**Security of installed apps:** a catalog can pause new installs of an app, and has a feed of
advisories about everything that it ever published.

- A request for an app of a catalog asks it at that moment whether new installs are paused
  (`installs_paused`), whatever the caller saw before: the Armory at `api/v1/apps/<id>` beside
  `catalog.json`, or the catalog if that is not found, so it is only a file. Then the request is refused (`403`), and its
  error names the `entry_digest`. The worker asks again before it copies anything. Installs go on
  once the catalog has a fixed release, or a waiver for that digest.
- If the catalog gives no answer, a request with `artifact_imports` is accepted, and waits until the
  worker has its answer. One that only names a `catalog_source` needs nothing from there, and goes on.
- Nothing that is installed is stopped, changed or removed. It can also be rolled out again with the
  same entry, started and rolled back.
- Starport reads `advisories.json` beside each catalog that Pylon lists: when it starts, every 15
  minutes, and within a minute after the machine slept. It compares them itself with the
  `catalog_source` and the image digests of each installation. The request is the same whatever is
  installed, has no credentials, and follows no redirect.
- `GET /api/v1/projects/{project}/installations/{installation}/advisories` has those about one
  installation, as an `AdvisoryFeed` of Work-Fort/Proto. `generated_at` is when they were last compared. Without it
  nothing is known, as for a release without the digest of its entry: that is never safe.
- Each advisory is logged once for an installation, as a warning.

**Reconciliation:** each change of an installation raises its generation, and
records an operation in the same transaction. Every 5 seconds the reconciler goes on
with what is open:

1. Check that everything is still approved, and that the routes are as approved.
2. Pin the images that run now as rollback, and then the new ones as deployed. If
   Factory refuses, nothing starts.
3. Make the private network, the database, and one VM per component, which is only for
   this generation. Only the publishable ports of front components get a port on the host.
4. Wait for the database, and run the migration once.
5. Tell every VM the addresses of the others and of the database, start them with their
   secrets and wait until they are ready.
6. Point the endpoints at the new revision, and read route and endpoint again.
7. Record the revision as active, and stop and remove the VMs of the one before.

A stop and an uninstall withdraw the endpoints before anything stops. If Pylon gives no
answer they wait. If an operator has disabled the endpoint, Starport leaves it as it
is and goes on; it withdraws the old address once the endpoint is enabled again.

Components find each other, and jobs the database, by these variables. A release can't
set any that begin with `STARPORT_`:

| Variable | |
|---|---|
| `STARPORT_HOST_<COMPONENT>` | the private IP address of a component of the same revision, such as `STARPORT_HOST_MY_API` for `my-api` |
| `STARPORT_DATABASE_HOST`, `_PORT`, `_NAME`, `_USER` | the database, by its private IP address. Its password is a secret file |
| `STARPORT_UPSTREAM_TLS_<SLOT>` | the directory with the certificate for an ingress slot: `/etc/starport/upstream-tls/<slot>`, with `client.crt`, `client.key` and `ca.crt`. Read them again when they change, since the node renews them |

Nexus assigns the addresses when it makes the VMs, and keeps them over a restart. Nothing
starts before all of them are known; there are no names to fall back to. A database
instance that is replaced gets another address. Starport then restarts the components that
run, with the new one, so they are briefly away.

**Networks:** each installation has a Nexus network of its own, and another one where
restores are checked. Both have the isolation `strict`, no firewall rules and no VPN
exposure. Their VMs reach each other and nothing else: not the host or its DNS, not the
LAN or VPN, not the internet. The only way in is a published port of a front component;
a database, a job and a restore check have none. There is no setting for outbound access.

Starport takes no network that differs in ID, name, block, isolation, exposure or rules,
or that has a VM which Starport didn't make for it. It checks that on each pass of a
rollout, and again before it starts a component, database, job or restore check. If it
doesn't fit, nothing starts, and an operator has to put the network right: Starport
doesn't change it. A VM that already runs isn't stopped for it.

A **rollback** goes back to a revision that was active before, and runs no migration. It
is refused if the credential or size of the database has changed since, or the images
of the revision aren't kept any more: roll out a new release instead.

Each VM and pin is recorded before it is made, under a name that stays the same, so
after a restart nothing is made twice or forgotten. Before each change the reconciler
checks that the operation is still wanted. If a rollout fails, the old revision goes
on, and the pins go back to it. The image of a removed component stays pinned for
`rollback_window_hours` (7 days).

If a VM of a running installation has stopped, Starport starts it again. If one is gone,
it records a `start` by `service:starport`: a new generation with new VMs for all
components, like any other start. If that fails, Starport withdraws the endpoints of the
lost VM and tries again in the next hour of the clock.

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
- If the slot has a server name, every Pylon must have the route with that name and CA
  source. Starport then makes a TLS handshake with the revision, and only one that shows
  a certificate for exactly that name gets the endpoint. `upstream_tls_server_name` and
  `upstream_tls_internal_ca_configured` in the binding say what the routes have, not that a
  handshake succeeded; they are empty if a route doesn't fit or can't be read.
- Each VM gets a drive, an enrollment and a key of its own, before it starts. They are
  retired when it is replaced, stopped or uninstalled, or the slot is taken away. First of
  all a node must have the slot's issuer profile; otherwise no token is made.
- If Pylon gives no answer the binding is `unavailable`: try again. That and
  `mismatch` don't prove that nothing is served.

**Databases:** an installation has at most one private PostgreSQL database, on a
drive of its own. `app.Worker` runs it on Nexus and `app.Tasks` takes requests:

- **Private:** it is only on the installation's private network and publishes no
  port. Nexus gets the password as a file with each start, and PostgreSQL reads it
  from there. The role of the app is never a superuser, and the superuser has no
  password and can't sign in over the network.
- **Its own image:** a release has to name `ghcr.io/work-fort/starport-postgres:18` or
  `:19`, or a copy of it in Factory. 17 still runs, but gets no new images. That is the
  official Debian image with the entrypoint `starport-pg`. It sets the password over the
  local socket before PostgreSQL listens on the network, so Starport never runs a
  command in a VM. The official image alone doesn't become ready.
- **From Debian bookworm to trixie:** the images are on trixie now, whose C library sorts
  text by newer rules. For a database of 18 that an image on bookworm made, its owner has
  to run `REINDEX DATABASE` and then `ALTER DATABASE ... REFRESH COLLATION VERSION` once.
- **Observed, not restarted:** the VM says over HTTP, on port 15432 (15433 if PostgreSQL
  has that one), that this instance is ready. Starport replaces an instance that has
  ended. Nexus must not restart one by itself, so it has to support `observe_only` in
  health checks; otherwise Starport refuses to start a database.
- **One writer:** each instance has an epoch, which must be recorded as the writer
  of the drive before the instance starts. It is only given up once Nexus says that
  the instance has stopped and the drive is free. If that isn't certain, nothing
  else starts.
- **Kept:** an uninstall stops the database and keeps its ID, drive, backups and
  image pin. `retain` is the default and the only retention policy.
- **Backups** are drive snapshots, as after a power cut: PostgreSQL recovers from
  its log. They don't raise the generation, and stay on the storage of the drive.
  `backup_policy` makes them on a schedule; only those are removed again, when there
  are more than `keep_count`.
- **A restore** names a backup and makes a fresh drive. It is started on a network of
  its own, where it doesn't listen, gets the present password and is read in full. Only
  if that ends with exit code 0 does the database move to it. The drive before is kept.
- **A rotation** changes the password of the role itself, with a short restart, and
  then rolls out a revision whose components have the new version. A version that was
  replaced never comes back.

**Jobs** run one approved image once, with a time limit and no port. An operator
approves purpose, image, network and secret versions; that is checked for the
request and again before the start. `starport:run_job` is a permission of its own.
A migration has one run for its rollout, revision and database, ever. If it isn't
known what it did, traffic doesn't move until Starport finds that out from Nexus;
nobody can declare it. Destructive migrations and major upgrades never run.

Databases and jobs use the installation's enrollment like components do: its pin
credential and prefix, its pull credential and its secrets. If Factory refuses the
pin, no database or job starts.

**An uninstall** needs `starport:admin` and is final. Once nothing runs any more, the
slug is free. The enrollment isn't: another installation with that slug needs one of
its own, with another prefix and network.

Nexus's policy must let Starport's principal list all VMs of the node, change and read the
environment of its own, use the tag `do-not-reap` for all of its long-running VMs, and
`allow_root` for the database VM. It needs no permission to run commands in VMs (`vm:exec`). The
entrypoint only is root to make the data directory, and then runs as user 999. It leaves
the owner of the drive as it is, which Nexus needs for snapshots.

**Upgrading** from a version that ran the official PostgreSQL image: upgrade Nexus first,
and then roll out a release with the image above right after Starport. Its data stays.

**Not there yet:** readiness checks over HTTPS (use an HTTP port for them), public
ingress, and ad hoc jobs without a database.

## Web UI

[Scope](https://github.com/Work-Fort/Scope) loads the UI from `/ui/remoteEntry.js` and
shows it at `/starport`: installations with their components, ingress, image pins,
revisions, operations, database and jobs. It can do what the person who is signed in to
Scope may do in the API.

It also finds [apps in catalogs](#apps-from-a-catalog) and installs them, by the same rules as
`starport install`. Which catalogs the Fort approves comes from Pylon's `GET /api/catalog-sources`,
which the UI asks for at `/forts/<fort>/api/catalog-sources`, beside the services. The browser
reads each catalog itself and without credentials, so the catalog has to allow that with
`Access-Control-Allow-Origin`. The [security advisories](#security) come from Starport.

`GET /api/v1/projects` tells callers in which projects they may read something, and which
permissions they have there. Without any the list is empty:

```json
{"principal": "user:<sub>", "projects": [
  {"project_id": "prj_1", "permissions": ["starport:write"], "installation_grants": {"spi_1": ["starport:admin"]}}]}
```

## Develop

`mise run ci` runs the linters, the tests and a release build. Tests use
SQLite, and PostgreSQL too if `STARPORT_TEST_POSTGRES_DSN` names a server where
they may create databases. CI always runs both. Those of the container runtime use fakes of
Docker and Podman, and also the real engine if its socket is there, or those that
`STARPORT_TEST_ENGINES` names, as `unix://` paths with commas. The restore drill starts a server of its
own, and is skipped without `initdb`. `mise run check:postgres-image <image> <major>`
checks a built `Dockerfile.postgres` with docker, as CI does.

The UI is in `web`: SolidJS with the components of `@voidable/ui`, and no CSS of its own.
`mise run web:build` builds it, and `build:release` embeds that. `mise run build:dev`
leaves it out. For `pnpm dev` in `web`, set `STARPORT_URL` to a running Starport, and
`STARPORT_PYLON_URL` to a Pylon for the catalogs; requests are sent on
without signing in, which Scope does otherwise. `web/public/mfe-verify.json`
has made-up data and journeys for Scope's verifier of microfrontends.
