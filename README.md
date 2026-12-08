# enclava-go

Enclava is a company knowledge and AI platform delivered as a single Go
binary with an embedded dashboard. It stores metadata in PostgreSQL,
vector search in Qdrant, and routes OpenAI-compatible inference to
customer-local or confidential-compute endpoints (privatemode, tinfoil,
openai_compatible, redpill). Connectors ingest content from Slack, Teams,
GitHub, GitLab, Jira, Linear, Notion, and Google Drive; an extraction
pipeline parses and OCRs documents for retrieval-augmented chat and search.

## Features

- OpenAI-compatible inference API backed by local or confidential providers
- Retrieval-augmented chat and search (Qdrant, configurable embedding models)
- Document extraction with sandboxed native tools (poppler, tesseract, bubblewrap)
- Connectors for Slack, Teams, GitHub, GitLab, Jira, Linear, Notion, Google Drive
- Embedded web dashboard with session auth, roles, and scoped API keys

## Quickstart

    cp .env.example .env
    docker compose up --build

Set `PRIVATEMODE_API_KEY` in `.env` first; compose routes inference through
a bundled `privatemode-proxy`, which the provider requires. Set
`ENCLAVA_SECRETS_KEY` (`openssl rand -base64 32`) to store connector
credentials from the dashboard.

The dashboard is at http://localhost:8080/dashboard. Create the first
tenant and admin user from inside the running container:

    docker compose exec enclava /usr/local/bin/app bootstrap \
      --email admin@example.com --issue-key

Without `--password`, a generated admin password is printed exactly once
along with the bootstrap API key. Without `--tenant`, bootstrap sets up the
tenant the dashboard signs in to (`SESSION_TENANT_SLUG`, default
`bootstrap`). There is no HTTP signup; database access authorizes
bootstrap.

A model has to be priced before it can be called: without price rows it is
refused with `price_missing`. An administrator sets prices in the
dashboard. With `SEED_MODEL_PRICES=true`, which the standalone image sets,
startup instead gives every model the configured provider lists
model-level price rows — from `MODEL_RATES` (`model=input:output[:cached]`
USD micros per 1M tokens, `;` separated), else at rate 0. Existing price
rows are never changed; a model that appears later is picked up on the
next start, and a provider that is down at startup is retried in the
background.

PDF and image OCR parsing runs in a companion `extract-worker` container
(same image, `enclava extract-worker`). bubblewrap cannot create namespaces
inside Docker, so the app talks to the worker over a unix socket on the
shared `extract-worker-socket` volume; the worker has no network, a
read-only root filesystem and all capabilities dropped — the container
itself is the sandbox. Non-compose deployments either run the worker the
same way or leave `ENCLAVA_EXTRACT_WORKER_SOCKET` unset and rely on
bubblewrap on a host that permits it.

## Hosted instance

An instance behind an LLM router and a central sign-in is configured from
the environment alone:

    INFERENCE_PROVIDER=openai_compatible
    OPENAI_COMPATIBLE_BASE_URL=https://router.example.com/v1
    OPENAI_COMPATIBLE_API_KEY=<instance router key>
    OIDC_ISSUER_URL=https://id.example.com
    OIDC_CLIENT_ID=<client id>
    OIDC_CLIENT_SECRET=<client secret>
    OIDC_ADMIN_SUBJECTS=<issuer subject of the owner>

- **Router** — it must serve `/v1` at its origin root (a path prefix is
  rejected) and list the embedding model `DEFAULT_EMBEDDING_MODEL`, plus
  `UTILITY_MODEL` when set, under `/v1/models`. Vectors are shortened here,
  not by the router: the default `qwen3-embedding-4b` must return at least
  `DEFAULT_EMBEDDING_DIMENSIONS` (1024); any other model is stored at full
  size. Set both `OPENAI_COMPATIBLE_*` values — one alone fails startup
  rather than borrow the `PRIVATEMODE_*` key or origin.
- **Prices** — the standalone image starts the app with
  `SEED_MODEL_PRICES=true`. The router is the cost authority, so leave
  `MODEL_RATES` unset: the rate-0 rows keep usage metered without pricing
  it twice.
- **Sign-in** — the `OIDC_*` values register the issuer on the login
  tenant at every start; users are created on first login with the role
  `OIDC_JIT_ROLE` (default `member`), `OIDC_ADMIN_SUBJECTS` with `admin`.
  Register `<dashboard origin>/auth/oidc/env/callback` with the issuer.
  `LOCAL_PASSWORD_LOGIN=false` leaves the issuer as the only way in.
- **Bootstrap** — run `enclava bootstrap` once before the first sign-in:
  it creates the roles those logins are given, in the login tenant.

## Local development

    make build   # CGO_ENABLED=0 go build -> ./enclava
    make test    # go test ./... + entrypoint smoke test
    make ci      # fmt-check, vet, test, lint

Unit tests run offline. The PostgreSQL and Qdrant integration suites
fail hard unless real services are provided:

    ENCLAVA_TEST_DATABASE_URL=postgres://enclava:enclava@localhost:5432/enclava_test
    QDRANT_INTEGRATION_URL=http://localhost:6333

Native dependencies for extraction: poppler, tesseract, and bubblewrap
(used to sandbox parsing and OCR subprocesses).

API reference: docs/api.md

## Observability

Prometheus metrics are served at `GET /metrics` on the main port, protected
by `METRICS_TOKEN` (or `METRICS_AUTH_DISABLED=true`); it includes HTTP
request totals and latency histograms by route plus runtime/process metrics.
Set `OTEL_EXPORTER_OTLP_ENDPOINT` (optionally `OTEL_SERVICE_NAME`) to enable
OTLP/HTTP trace export; outbound inference client calls are traced too.
