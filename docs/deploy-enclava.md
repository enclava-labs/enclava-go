# Deploying on Enclava

One shifra instance per client runs as one signed, digest-pinned container
inside an AMD SEV-SNP TEE on enclava.dev. Its memory and storage are
encrypted against the host. An enclave can reach only allow-listed public
hosts, has no shell, and keeps nothing except what is on its encrypted
`/data` volume, so everything the instance needs is in the image and on that
volume: the app, its PostgreSQL and its Qdrant.

What stays outside is the LLM router that serves inference and the sign-in
issuer. Both are public hosts on the egress list.

The price is that there is no way in. No shell and no database connection
means `enclava bootstrap` has nowhere to run against a deployed instance; the
image runs it itself on a fresh volume (see [First boot](#first-boot)).

Read [the platform's own deploy guide](https://docs.enclava.dev/getting-started/manual-oci-deploy)
alongside this; it is the authority on the CLI. This page is the
shifra-specific part. `enclava.toml` in the repository root is the app
definition.

## What the image contains

`docker build .` builds the standalone image (the default and last stage of
the `Dockerfile`); `.github/workflows/container.yml` publishes and signs it.

| Part | Version | Where it comes from |
|---|---|---|
| Base | Debian 13 (`debian:13-slim`) | Docker Hub |
| App | this repository, built with `golang:1.27.3-alpine`, static | `/usr/local/bin/app` |
| PostgreSQL | 17 | Debian package `postgresql-17`, binaries in `/usr/lib/postgresql/17/bin` |
| Qdrant | v1.15.5, pinned by image digest (build argument `QDRANT_VERSION`) | the server binary copied from the official `qdrant/qdrant` image to `/usr/local/bin/qdrant` |
| Parsers | Poppler, Tesseract with English data, bubblewrap | Debian packages |
| Entrypoints | `standalone-entrypoint.sh`, `enclava-go-cap-entrypoint` | `docker/` |

Debian is the base because the Qdrant binary is linked against glibc, and
Debian 13 is what Qdrant's own image runs on.

Everything runs as the unprivileged user `app` (10001:10001), on a read-only
root filesystem with all capabilities dropped. Nothing listens on the network
except the app on port 8080:

- PostgreSQL has `listen_addresses = ''` and a unix socket in `/data/pg`.
- Qdrant binds REST (6333) and gRPC (6334) to `127.0.0.1`, has telemetry off,
  and keeps storage and snapshots in `/data/qdrant`.

`--target runtime` builds the app alone, without the two stores. Compose uses
it; see [Local development](#local-development).

## What the entrypoint does

`docker/standalone-entrypoint.sh`, in order, on every start:

1. Creates the PostgreSQL cluster in `/data/pg` if the volume has none, and
   starts PostgreSQL.
2. Starts Qdrant on `/data/qdrant`.
3. Waits until both answer, and creates the `enclava` database if it is
   missing.
4. Waits for the required config keys, then loads every file in the config
   directory into the environment, the same way
   `docker/enclava-go-cap-entrypoint` does.
5. Generates the API key pepper and the connector secrets key if they were
   not delivered (see [Config keys](#config-keys)).
6. On a volume that has not been bootstrapped, creates the workspace with
   `app bootstrap`.
7. Starts the app through `enclava-go-cap-entrypoint`, which applies pending
   migrations at start and restarts the app if it crashes. It starts it
   with `SEED_MODEL_PRICES=true`, so the app prices the router's models
   (see [First boot](#first-boot)); the plain binary does not.

It then supervises all three. A stop signal stops the app first, then
Qdrant, then PostgreSQL. If PostgreSQL or Qdrant exits, the entrypoint stops
the rest and exits with a failure status, so the platform restarts the
container. A populated volume goes through the same steps; steps 1, 5 and 6
find their work done and skip it.

## Config keys

The platform delivers config as files in `/state/.enclava/config/<KEY>`.
Outside the platform the entrypoint also accepts `/data/.enclava/config`, or
any directory named by `ENCLAVA_CONFIG_DIR`.

Required. The entrypoint does not start the app until all are present:

| Key | Value |
|---|---|
| `INFERENCE_PROVIDER` | `openai_compatible` |
| `OPENAI_COMPATIBLE_BASE_URL` | `https://<router host>/v1`. The router must serve `/v1` at its origin root and offer the embedding model. |
| `OPENAI_COMPATIBLE_API_KEY` | Secret. The router key of this instance. |
| `OIDC_ISSUER_URL` | `https://id.enclava.ai` |
| `OIDC_CLIENT_ID` | The sign-in client of this instance. |
| `OIDC_CLIENT_SECRET` | Secret. |
| `OIDC_ADMIN_SUBJECTS` | Comma-separated subjects that become workspace admins on sign-in. |
| `BOOTSTRAP_EMAIL` | The owner's address. Read once, on a fresh volume. |

Generated inside the enclave on first boot, kept in `/data/.secrets/` and
reused afterwards, so that nobody outside holds a copy. Leave
`API_KEY_PEPPER` undelivered; a delivered value wins, and must then be
delivered on every deploy. `ENCLAVA_SECRETS_KEY` cannot be delivered at all:
the platform reserves config keys that start with `ENCLAVA_`.

| Key | Use |
|---|---|
| `API_KEY_PEPPER` | Keys the hashes of stored API keys. |
| `ENCLAVA_SECRETS_KEY` | Seals connector credentials added in the dashboard. |

Optional:

| Key | Use |
|---|---|
| `PUBLIC_BASE_URL` | The `https://` origin of the instance. Connector OAuth redirect URIs are built from it; without it connector OAuth is off. |
| `MODEL_RATES` | Rate cards for the instance's internal usage meter, applied when the price rows are seeded. Unset, every model of the router gets a zero-rate price row; the router is the cost authority. |
| `BOOTSTRAP_SLUG` | Workspace slug, default `bootstrap`. It must equal `SESSION_TENANT_SLUG`, so leave both unset. |
| `OIDC_REDIRECT_PATH`, `OIDC_JIT_ROLE`, `LOCAL_PASSWORD_LOGIN` | Sign-in behaviour; see the README. |
| `DEFAULT_EMBEDDING_MODEL`, `DEFAULT_EMBEDDING_DIMENSIONS`, `UTILITY_MODEL` | Models the router must offer. |
| `API_KEY_HASH_ALGO` | The entrypoint defaults it to `hmac_sha256`. |
| `METRICS_TOKEN` | Protects `/metrics`. |

Set by the entrypoint; do not deliver them: `DATABASE_URL` (the socket in
`/data/pg`), `QDRANT_URL` (`http://127.0.0.1:6333`), `TMPDIR` (`/data/tmp`,
emptied on every start). `ENCLAVA_DATA_DIR=/data` is fixed in the command in
`enclava.toml` and must stay equal to the storage path there.

The sign-in client needs the redirect URI
`https://<instance host>/auth/oidc/env/callback` registered at the issuer.
The app builds it from the forwarded host and scheme, which it trusts in this
image (`TRUST_PROXY_HEADERS` defaults to `true`).

## Egress

Fixed at `create`; changing it later means destroy and create again, and
destroy deletes the volume. Private ranges are blocked either way. The list
in `enclava.toml`, all on port 443:

- `id.enclava.ai`: the sign-in issuer.
- The router host. `enclava.toml` carries the placeholder
  `router-host.invalid`, which never resolves; replace it with the host of
  `OPENAI_COMPATIBLE_BASE_URL` before `create`.
- Connectors: `slack.com`, `api.github.com`, `github.com`, `gitlab.com`,
  `api.linear.app`, `api.notion.com`, `graph.microsoft.com`,
  `login.microsoftonline.com`, `www.googleapis.com`, `sheets.googleapis.com`,
  `oauth2.googleapis.com`.

Not on the list, because the host differs per client: a Jira site
(`<site>.atlassian.net`), a self-hosted GitLab or GitHub Enterprise, and
outbound MCP tool servers. A client that needs one gets its host added before
`create`. An instance created without it cannot use that source.

## Resources

- CPU `1500m`. The confidential VM has four vCPUs and the platform's own
  containers take the rest; a larger request is refused at `create`.
- Memory `8Gi`: Qdrant 4Gi, PostgreSQL 1Gi, the app and its parser processes
  2Gi, 1Gi for the page cache. Qdrant holds vectors and their index in
  memory, about 4.5 KB per chunk at 1024 dimensions, so this is sized for
  roughly 700,000 chunks.
- Storage `16Gi` on `/data`: PostgreSQL 3Gi, Qdrant 6Gi including room for
  one snapshot, stored documents 4Gi, scratch 2Gi, 1Gi spare.

## Parser sandbox

Poppler and Tesseract parse untrusted documents on the same machine as
everything else, so each run is wrapped in bubblewrap: its own namespaces, no
network, only the read-only toolchain and its own work directory. In Compose
the same job is done by the `extract-worker` container, which has no network
at all. In the enclave there is one container, `ENCLAVA_EXTRACT_WORKER_SOCKET`
stays unset, and bubblewrap runs inside it.

That works only if the container runtime allows unprivileged user namespaces
and mounts (in Docker terms `--security-opt seccomp=unconfined --security-opt
apparmor=unconfined`; no capabilities and no root are needed). On Enclava
this is a runtime setting for the workload, not an `enclava.toml` key; ask
for it for this app. Without it the app starts and reports PDF and OCR
parsing as unavailable.

## First boot

On an empty volume the entrypoint initialises PostgreSQL and Qdrant,
generates the two secrets, and runs

```
app bootstrap --tenant bootstrap --email "$BOOTSTRAP_EMAIL" --issue-key
```

That creates the workspace, its roles (`admin`, `knowledge_manager`,
`member`) and one local admin user. Sign-in through the issuer needs those
roles, which is why `BOOTSTRAP_EMAIL` is required. The command prints
the admin's generated password and an admin API key once, to the container
log, and nowhere else:

```
tenant bootstrap created
admin email: owner@example.com
password: ...
api key: enc_...
```

Workload logs are encrypted to the log key bound to the app; read them with

```bash
enclava logs --app shifra \
  --log-private-key-file ~/.enclava/shifra-log-key.private \
  | grep -A3 'tenant bootstrap created'
```

Later boots skip this step (the marker is `/data/.bootstrapped`).

The app, started by this image with `SEED_MODEL_PRICES=true`, then asks the
router for its models and gives each one price rows, from `MODEL_RATES` or
at rate 0: a model without a price is refused, and nobody has been able to
sign in and set one. Rows that exist are never changed, so later boots only
add rows for models the router has started to serve. If the router does not
answer, the app starts anyway and tries again every 30 seconds.

People sign in through `id.enclava.ai`. A subject listed in
`OIDC_ADMIN_SUBJECTS` becomes an admin on first sign-in and every other
subject gets the `OIDC_JIT_ROLE` role, so the bootstrap password is needed
only as a way in when the issuer is unavailable. With
`LOCAL_PASSWORD_LOGIN=false` it cannot be used on the dashboard at all. The
local admin and a person signing in with the same address are separate
users.

## How the platform provisioner deploys it

Unattended, through the enclava-paas partner API and its `shifra` template,
which mirrors `enclava.toml`: image digest and signer, command, storage,
resources, health check and egress are fixed in the template, and the router
host comes from the template's configuration. For each instance the
provisioner:

1. Creates, on the platform side, the router account and key for the
   instance and the OpenID Connect client with the redirect URI above.
2. Creates the app from the template and deploys it with the required keys
   and a storage password it keeps. It delivers neither `API_KEY_PEPPER` nor
   `ENCLAVA_SECRETS_KEY`.
3. Waits for `running` and `unlocked`. The health check is `GET /livez`.
4. Keeps the storage password: it is needed again after every restart.

Nothing has to be read from the logs for this. The owner signs in through
the issuer as one of `OIDC_ADMIN_SUBJECTS`.

## Deploying by hand

For the enterprise path, where the client holds the keys, and for testing.

1. Edit `enclava.toml`: replace the router host, and add any per-client
   connector host.
2. Push to `main`; the workflow builds and signs the image and records its
   digest. Verify the signer:

   ```bash
   cosign verify \
     --certificate-identity https://github.com/<org>/<repo>/.github/workflows/container.yml@refs/heads/main \
     --certificate-oidc-issuer https://token.actions.githubusercontent.com \
     ghcr.io/<org>/<repo>@sha256:<digest>
   ```

3. Create the app, pinning that signer, and bind a log key:

   ```bash
   enclava create --image ghcr.io/<org>/<repo>:latest \
     --signer-subject https://github.com/<org>/<repo>/.github/workflows/container.yml@refs/heads/main
   enclava log-key generate --app shifra --key-id shifra-logs \
     --private-key-file ~/.enclava/shifra-log-key.private
   ```

4. Deploy with the configuration:

   ```bash
   enclava deploy --image ghcr.io/<org>/<repo>@sha256:<digest> \
     --storage-password-file ~/.enclava/shifra-storage-password \
     --set INFERENCE_PROVIDER=openai_compatible \
     --set OPENAI_COMPATIBLE_BASE_URL=https://<router host>/v1 \
     --set OIDC_ISSUER_URL=https://id.enclava.ai \
     --set OIDC_CLIENT_ID=<client id> \
     --set OIDC_ADMIN_SUBJECTS=<subject> \
     --set BOOTSTRAP_EMAIL=owner@example.com \
     --set PUBLIC_BASE_URL=https://<instance host> \
     --set-file OPENAI_COMPATIBLE_API_KEY=/secure/path/router-key \
     --set-file OIDC_CLIENT_SECRET=/secure/path/oidc-client-secret
   ```

5. Wait for `running` and `unlocked`, then back up the recovery material and
   keep it off this machine:

   ```bash
   enclava status --app shifra --json
   enclava key backup --out ~/shifra-recovery.json
   ```

## Day two

- **Restarts.** Password mode: after every restart or platform roll the
  instance boots locked and serves nothing until
  `enclava unlock --app shifra --password-file …`, or the same call through
  the partner API. A `deploy` with `--storage-password-file` unlocks it
  itself. PostgreSQL and Qdrant come back with the volume; nothing is
  initialised twice.
- **Upgrades.** Deploy the new digest under the same app name. `/data` and
  the delivered config are kept; the app applies its migrations at start. A
  new PostgreSQL major version or a Qdrant version that cannot read the
  existing storage is not handled by the image and needs a migration plan
  first.
- **Backups.** `enclava key backup` holds the platform's keys, not the
  volume. **The volume is the only copy** of the workspace, its users and
  API keys, the indexed documents, the vectors, the generated pepper and
  secrets key. Nobody outside the enclave can dump it, and Qdrant snapshots
  land on the same volume. If the volume is lost the instance starts empty:
  sources have to be connected and synced again and API keys reissued.
  Billing does not live here; the router and the platform hold it.
- **Destroy.** `enclava destroy --app shifra` deletes the volume.

## Local development

`docker compose up --build` keeps the multi-container setup: the app
(`--target runtime`), the `extract-worker` sidecar with no network, and the
official PostgreSQL and Qdrant images. Nothing in it uses the standalone
entrypoint.

`./docker/standalone-entrypoint-smoke.sh` exercises the entrypoint with
stand-ins for the stores and the app: a fresh volume, a stop signal, a
populated volume and a store that dies.

To run the standalone image itself in the enclave's shape:

```bash
docker build -t shifra-standalone .
docker run --rm --read-only --cap-drop ALL --user 10001:10001 \
  --security-opt seccomp=unconfined --security-opt apparmor=unconfined \
  -v shifra-data:/data -p 8080:8080 \
  -e INFERENCE_PROVIDER=openai_compatible \
  -e OPENAI_COMPATIBLE_BASE_URL=https://<router host>/v1 \
  -e OPENAI_COMPATIBLE_API_KEY=<key> \
  -e BOOTSTRAP_EMAIL=owner@example.com \
  shifra-standalone
```

## What this deployment does not do

- It does not make the router or the models behind it confidential; prompts
  and document text sent for inference leave the enclave.
- It does not keep the instance available: the platform can restart or stop
  it, and after a restart it stays locked until it is unlocked.
