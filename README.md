# Package Tracker

A small, self-contained parcel-tracking app written in Go. It keeps a list of
tracking numbers and links each one to the carrier's tracking page.

The Go rewrite replaces Flask, Jinja, gunicorn, and the required Valkey service
with one statically linked binary. Templates and Bootstrap assets are embedded
in the binary, and trackings live in an embedded SQLite database.

## Run it

Requires Go 1.23 or newer.

```sh
go run ./cmd/package-tracker
```

Open <http://localhost:8000>.

| Variable | Default | Purpose |
| --- | --- | --- |
| `DB_PATH` | `data/package-tracker.db` | SQLite database file; its directory is created automatically. |
| `LISTEN_ADDR` | `:<PORT>` | Full listen address. Use this to bind to a specific interface. |
| `PORT` | `8000` | Port used when `LISTEN_ADDR` is not set. |
| `CSRF_SECRET_KEY` | random per start | Signs CSRF tokens. Set a stable random value in production. The old Flask value can be reused. |
| `COOKIE_SECURE` | `false` | Set to `true` when the app is served over HTTPS so the CSRF cookie gets the `Secure` attribute. |

CSRF tokens must validate across app processes. If a shared database later
lets you run more than one replica, set the same `CSRF_SECRET_KEY` on every
replica. SQLite itself is intended for a single app instance; see
[Storage choice](#storage-choice).

### Docker Compose

[`compose.yaml`](compose.yaml) builds the image, runs it with a read-only root
filesystem, and mounts the SQLite data at `/data` using the named volume
`package-tracker-data`. That is the same volume name used by the `docker run`
example below.

```sh
cp .env.example .env
# Edit .env and set CSRF_SECRET_KEY to the output of: openssl rand -hex 32
docker compose up -d --build
```

Open <http://localhost:8000>. Stop any container already listening on port
`8000` first. `APP_PORT` in `.env` changes the host port if needed.

```sh
docker compose logs -f
docker compose down          # keeps the package-tracker-data volume
docker compose down -v       # also deletes the SQLite database
```

### Docker

The runtime image is `scratch` with a non-root user and only the app binary plus
the `/data` volume directory. It does not contain a shell or package manager.

```sh
docker build -t package-tracker .
docker run --rm -p 8000:8000 \
  -v package-tracker-data:/data \
  -e CSRF_SECRET_KEY="$(openssl rand -hex 32)" \
  package-tracker
```

The database is at `/data/package-tracker.db` inside the image. Mount a named
volume or a writable host directory there to persist it.

### Kubernetes

[`deploy/kubernetes/package-tracker.yaml`](deploy/kubernetes/package-tracker.yaml)
contains a single-replica Deployment, a `ReadWriteOnce` PVC for the SQLite file,
a ClusterIP Service, probes, and restricted pod/container security settings.
The CSRF Secret is deliberately not committed; create it first:

```sh
kubectl create namespace package-tracker
kubectl -n package-tracker create secret generic package-tracker-secret \
  --from-literal=csrf-secret="$(openssl rand -hex 32)"
kubectl apply -f deploy/kubernetes/package-tracker.yaml
kubectl -n package-tracker rollout status deployment/package-tracker
kubectl -n package-tracker port-forward svc/package-tracker 8000:80
```

The example pulls `bentastic27/package-tracker:latest`; pin a release tag for
production. It uses the cluster's default StorageClass, and the PVC needs a
filesystem that supports `ReadWriteOnce` access. Set `COOKIE_SECURE` to `"true"`
in the Deployment once HTTPS terminates in front of the Service.

**Why not a StatefulSet?** With exactly one replica, a Deployment is simpler and
provides everything needed here. A StatefulSet's stable network identity and
per-pod volume templates help stateful clusters of replicas, not a single SQLite
writer. The important setting is `strategy.type: Recreate`, which stops the old
pod before the new one mounts the ReadWriteOnce volume. Running multiple replicas
would mean multiple copies of SQLite or two writers—neither is safe for shared
data. Move to a shared database before scaling beyond one replica.

## Storage choice

**SQLite is the default because this app is a small, single-instance,
low-write workload.** It gives us durable storage, transactions, indexed
lookups, and an easy one-file backup without operating another service or
paying for a network round trip on every page. The pure-Go SQLite driver means
the app still builds with `CGO_ENABLED=0` and stays a single binary. The
stripped Linux binary is about 12 MB; the scratch container image is under
20 MB in the local build.

The other reasonable options:

- **Valkey/Redis (the old backend):** a good fit when several app replicas or
  other services need shared, frequently changing state. Here it added a
  container and service dependency for a handful of small records. If the app
  becomes multi-instance later, Redis remains the smallest migration from the
  old design.
- **PostgreSQL:** the better choice when there are many concurrent writers,
  multiple app instances need shared storage, or queries/access control grow
  beyond a simple list. That operational overhead is not justified yet.
- **A JSON file:** fewer dependencies, but rewrites the whole file and needs
  custom locking, atomic-write, and indexing code. SQLite is barely more code
  and already handles those concerns.

Persistence is behind `tracker.Store` in
[`internal/tracker/tracker.go`](internal/tracker/tracker.go). Handlers only see
that interface, so a future backend does not require rewriting the web layer.
SQLite is intentionally the only backend wired into this build rather than
keeping two production configurations that would both need testing.

## Migrating existing Valkey data

The original app stored each tracking in a Valkey/Redis hash keyed by tracking
ID. The importer copies that shape into SQLite, is safe to run repeatedly, and
never deletes or modifies source keys.

```sh
go run ./cmd/migrate-valkey \
  -host 127.0.0.1 -port 6379 \
  -db data/package-tracker.db
```

`VALKEY_HOST`, `VALKEY_PORT`, and `DB_PATH` are used as defaults for `-host`,
`-port`, and `-db`. The source database number can be selected with `-valkey-db`
(default `0`). Existing SQLite rows are left alone and reported as already
present; invalid or unreadable source records are reported and make the command
exit non-zero. Once the new app has been checked, the old Valkey service and
data can be retired separately.

## Behavior notes

The pages and fields match the original app, with a few intentional hardening
changes:

- Creating a tracking reuses an existing ID as a validation error instead of
  silently overwriting it.
- Editing a tracking's ID is an atomic rename and refuses to overwrite another
  tracking. The other fields still edit in place.
- Delete is a `POST` protected by a CSRF token rather than a `GET` link. Every
  mutation is CSRF-protected.
- Form descriptions are rendered with Go's contextual HTML escaping, and the
  response includes basic security headers.
- The list is sorted case-insensitively by description with the tracking ID as
  a stable tie-breaker.

`last_checked` is preserved in the SQLite schema as an RFC 3339 UTC timestamp,
though it is not shown in the current UI.

## Development

```sh
go test ./...
go vet ./...

CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o bin/package-tracker ./cmd/package-tracker
```

The test suite covers SQLite persistence and ordering, validation, the CRUD
handlers, CSRF enforcement, static assets, and the Valkey importer (using an
in-memory Redis test server).

### Layout

| Path | Responsibility |
| --- | --- |
| `cmd/package-tracker` | Configuration, process lifecycle, HTTP server startup. |
| `cmd/migrate-valkey` | One-time, idempotent Valkey/Redis to SQLite importer. |
| `internal/app` | Handlers, CSRF, middleware, embedded HTML/CSS/JS/Bootstrap. |
| `internal/tracker` | Domain model, validation, provider URLs, storage interface. |
| `internal/store/sqlite` | SQLite schema and `tracker.Store` implementation. |
| `compose.yaml` | Local Docker Compose stack with persistent SQLite storage. |
| `deploy/kubernetes/package-tracker.yaml` | Single-replica Kubernetes Deployment, PVC, and Service example. |

Bootstrap and Bootswatch assets are vendored locally under `internal/app/static`
so the UI does not depend on a third-party CDN. See
[`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md).
