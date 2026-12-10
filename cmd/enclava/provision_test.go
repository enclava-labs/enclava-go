package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"enclava-go/internal/billing"
	"enclava-go/internal/config"
	"enclava-go/internal/inference"
	"enclava-go/internal/llm"
	"enclava-go/internal/store/postgres"
	"enclava-go/internal/testdb"
)

// discoveredModels is the env provider as the provisioner sees it: only
// model discovery is ever called.
type discoveredModels struct {
	llm.Provider
	ids []string
	err error
}

func (d *discoveredModels) ListModels(context.Context) (llm.ModelsResponse, error) {
	if d.err != nil {
		return llm.ModelsResponse{}, d.err
	}
	var out llm.ModelsResponse
	for _, id := range d.ids {
		out.Data = append(out.Data, llm.Model{ID: id})
	}
	return out, nil
}

// provisionFixture composes the provisioner over a real PostgreSQL schema:
// the env endpoint seeded the way serve() seeds it on the bootstrap tenant
// while its provider is still down, and that provider then reporting two
// models (m1 with a rate card, m2 without → rate-0 rows).
type provisionFixture struct {
	db        *postgres.DB
	prov      *provisioner
	provider  *discoveredModels
	endpoints *postgres.EndpointsRepo
	billing   *billing.Service
	prices    *postgres.BillingRepo
	tenant    string
}

const fixtureEndpointID = "openai_compatible"

func newProvisionFixture(t *testing.T) provisionFixture {
	t.Helper()
	db := testdb.New(t)
	endpoints := postgres.NewEndpointsRepo(db)
	billingRepo := postgres.NewBillingRepo(db)
	billingSvc := billing.NewService(billingRepo)
	identity := postgres.NewIdentityRepo(db)

	provider := &discoveredModels{err: errors.New("connection refused")}
	if _, err := ensureEnvEndpoint(context.Background(), identity, endpoints, config.Config{
		Provider: fixtureEndpointID, OpenAICompatibleBaseURL: "https://router.example.com/v1",
		ProviderProbeTimeout: time.Minute,
	}, provider); err != nil {
		t.Fatalf("seed env endpoint: %v", err)
	}
	tenant, err := identity.GetTenantBySlug(context.Background(), "bootstrap")
	if err != nil {
		t.Fatalf("bootstrap tenant: %v", err)
	}
	provider.err, provider.ids = nil, []string{"m1", "m2"}
	prov := &provisioner{
		provider: provider, endpoints: endpoints,
		billingRepo: billingRepo, billingSvc: billingSvc,
		rates:            map[string]rateCard{"m1": {Input: 1000, Output: 2000, CachedInput: 500}},
		discoveryTimeout: time.Minute,
	}
	return provisionFixture{
		db: db, prov: prov, provider: provider,
		endpoints: endpoints, billing: billingSvc, prices: billingRepo, tenant: tenant,
	}
}

func (f provisionFixture) sync(t *testing.T) {
	t.Helper()
	if err := f.prov.syncEnvModels(context.Background(), f.tenant, fixtureEndpointID); err != nil {
		t.Fatalf("sync env models: %v", err)
	}
}

func (f provisionFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.db.SQL.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count query: %v", err)
	}
	return n
}

// priceRows renders every stored price row of the tenant, so two reads
// compare equal only when no row was added, removed or rewritten.
func (f provisionFixture) priceRows(t *testing.T) string {
	t.Helper()
	rows, err := f.db.SQL.QueryContext(context.Background(), `
		SELECT concat_ws('|', id, subject_id, capability, unit_kind, rate_micros, currency, effective_from)
		FROM billing_prices WHERE tenant_id = $1::uuid ORDER BY id`, f.tenant)
	if err != nil {
		t.Fatalf("list price rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatalf("scan price row: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("price rows: %v", err)
	}
	return strings.Join(out, "\n")
}

func (f provisionFixture) rates(t *testing.T, model, capability string) map[billing.UnitKind]int64 {
	t.Helper()
	prices, err := f.billing.LatestPrices(context.Background(), f.tenant, billing.PriceSubjectModel, model, capability, time.Now())
	if err != nil {
		t.Fatalf("latest %s %s prices: %v", model, capability, err)
	}
	rates := map[billing.UnitKind]int64{}
	for _, p := range prices {
		rates[p.Unit] = p.RateMicros
	}
	return rates
}

func (f provisionFixture) boundModels(t *testing.T) []string {
	t.Helper()
	e, err := f.endpoints.Get(context.Background(), f.tenant, fixtureEndpointID)
	if err != nil {
		t.Fatalf("get env endpoint: %v", err)
	}
	return advertisedModels(e)
}

// TestSyncEnvModelsIsIdempotentAndComplete: a fresh instance binds every
// discovered model and prices every unit each of the endpoint's capabilities
// can bill — so no call is refused with price_missing — and a restart changes
// no row.
func TestSyncEnvModelsIsIdempotentAndComplete(t *testing.T) {
	f := newProvisionFixture(t)
	f.sync(t)

	if got := f.boundModels(t); !slices.Equal(got, []string{"m1", "m2"}) {
		t.Fatalf("bound models = %v, want [m1 m2]", got)
	}

	// Every capability the env endpoint advertises is completely priced for
	// both models: chat, vision, responses and compact bill three unit kinds,
	// embeddings two.
	capabilities := []string{
		inference.CapabilityChat, inference.CapabilityEmbeddings, inference.CapabilityVision,
		inference.CapabilityResponses, inference.CapabilityCompact,
	}
	for _, model := range []string{"m1", "m2"} {
		for _, capability := range capabilities {
			rates := f.rates(t, model, capability)
			for _, unit := range inference.RequiredUnits(capability) {
				if _, ok := rates[unit]; !ok {
					t.Fatalf("%s %s has no %s price", model, capability, unit)
				}
			}
		}
	}
	if n := f.count(t, `SELECT count(*) FROM billing_prices WHERE tenant_id = $1::uuid`, f.tenant); n != 28 {
		t.Fatalf("billing_prices = %d, want 28", n)
	}
	if n := f.count(t, `SELECT count(*) FROM billing_prices WHERE tenant_id = $1::uuid AND subject_type <> 'model'`, f.tenant); n != 0 {
		t.Fatalf("non-model price rows = %d, want 0", n)
	}
	if n := f.count(t, `SELECT count(*) FROM billing_prices WHERE tenant_id = $1::uuid AND unit_quantity <> 1000000`, f.tenant); n != 0 {
		t.Fatalf("non-million unit quantities = %d, want 0", n)
	}

	// The carded model prices each unit kind; the uncarded model gets rate-0
	// rows so admission still passes.
	rates := f.rates(t, "m1", inference.CapabilityChat)
	if rates[billing.UnitInput] != 1000 || rates[billing.UnitOutput] != 2000 || rates[billing.UnitCachedInput] != 500 {
		t.Fatalf("m1 chat rates = %v, want {input:1000 output:2000 cached_input:500}", rates)
	}
	rates = f.rates(t, "m1", inference.CapabilityEmbeddings)
	if len(rates) != 2 || rates[billing.UnitInput] != 1000 || rates[billing.UnitCachedInput] != 500 {
		t.Fatalf("m1 embeddings rates = %v, want {input:1000 cached_input:500}", rates)
	}
	rates = f.rates(t, "m2", inference.CapabilityChat)
	if len(rates) != 3 {
		t.Fatalf("m2 chat prices = %d, want 3", len(rates))
	}
	for unit, rate := range rates {
		if rate != 0 {
			t.Fatalf("m2 %s rate = %d, want 0", unit, rate)
		}
	}

	before := f.priceRows(t)
	f.sync(t)
	if after := f.priceRows(t); after != before {
		t.Fatalf("second sync changed price rows:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if got := f.boundModels(t); !slices.Equal(got, []string{"m1", "m2"}) {
		t.Fatalf("bound models after second sync = %v, want [m1 m2]", got)
	}
}

// TestSyncEnvModelsKeepsExistingPricesAndAddsLaterModels: a price an
// administrator set is never overwritten or topped up, and a model the
// provider starts serving later is bound and priced on the next start.
func TestSyncEnvModelsKeepsExistingPricesAndAddsLaterModels(t *testing.T) {
	f := newProvisionFixture(t)
	ctx := context.Background()
	set := time.Now().UTC().Add(-time.Hour)
	if err := f.prices.PutPrice(ctx, f.tenant, "price_admin_m1_chat_input", billing.Price{
		SubjectType: billing.PriceSubjectModel, SubjectID: "m1",
		Capability: inference.CapabilityChat, Unit: billing.UnitInput,
		RateMicros: 7, UnitQuantity: 1, Currency: "EUR", EffectiveFrom: set,
	}, "admin", set); err != nil {
		t.Fatalf("put admin price: %v", err)
	}
	f.sync(t)

	if rates := f.rates(t, "m1", inference.CapabilityChat); len(rates) != 1 || rates[billing.UnitInput] != 7 {
		t.Fatalf("m1 chat rates = %v, want only the administrator's input rate 7", rates)
	}
	if n := f.count(t, `SELECT count(*) FROM billing_prices WHERE tenant_id = $1::uuid AND subject_id = 'm1' AND capability = $2`,
		f.tenant, inference.CapabilityChat); n != 1 {
		t.Fatalf("m1 chat price rows = %d, want 1", n)
	}

	before := f.priceRows(t)
	f.provider.ids = []string{"m1", "m2", "m3"}
	f.sync(t)

	if got := f.boundModels(t); !slices.Equal(got, []string{"m1", "m2", "m3"}) {
		t.Fatalf("bound models = %v, want [m1 m2 m3]", got)
	}
	if n := f.count(t, `SELECT count(*) FROM billing_prices WHERE tenant_id = $1::uuid AND subject_id = 'm3'`, f.tenant); n != 14 {
		t.Fatalf("m3 price rows = %d, want 14", n)
	}
	// Every earlier row is still there verbatim and only m3 rows were added.
	after := f.priceRows(t)
	for _, row := range strings.Split(before, "\n") {
		if !strings.Contains(after, row) {
			t.Fatalf("earlier price row %q was rewritten", row)
		}
	}
	if n := f.count(t, `SELECT count(*) FROM billing_prices WHERE tenant_id = $1::uuid AND subject_id <> 'm3'`, f.tenant); n != strings.Count(before, "\n")+1 {
		t.Fatalf("price rows of earlier models = %d, want %d", n, strings.Count(before, "\n")+1)
	}
}

// TestSyncEnvModelsFailedDiscoveryWritesNothing: a provider that is down
// leaves the endpoint and the price table untouched and reports the failure,
// and the retry that reaches it converges.
func TestSyncEnvModelsFailedDiscoveryWritesNothing(t *testing.T) {
	f := newProvisionFixture(t)
	ctx := context.Background()
	f.provider.err = errors.New("connection refused")

	if err := f.prov.syncEnvModels(ctx, f.tenant, fixtureEndpointID); err == nil {
		t.Fatal("sync with a failing provider returned nil")
	}
	if got := f.boundModels(t); len(got) != 0 {
		t.Fatalf("bound models after failed discovery = %v, want none", got)
	}
	if n := f.count(t, `SELECT count(*) FROM billing_prices WHERE tenant_id = $1::uuid`, f.tenant); n != 0 {
		t.Fatalf("billing_prices after failed discovery = %d, want 0", n)
	}

	attempts := 0
	retryEnvModelSync(ctx, time.Millisecond, func(ctx context.Context) error {
		if attempts++; attempts == 3 {
			f.provider.err = nil
		}
		return f.prov.syncEnvModels(ctx, f.tenant, fixtureEndpointID)
	})
	if attempts != 3 {
		t.Fatalf("retry attempts = %d, want 3 (stop at the first success)", attempts)
	}
	if got := f.boundModels(t); !slices.Equal(got, []string{"m1", "m2"}) {
		t.Fatalf("bound models after retry = %v, want [m1 m2]", got)
	}
	if n := f.count(t, `SELECT count(*) FROM billing_prices WHERE tenant_id = $1::uuid`, f.tenant); n != 28 {
		t.Fatalf("billing_prices after retry = %d, want 28", n)
	}
}

// TestRetryEnvModelSyncStopsWithContext: shutdown ends a retry loop whose
// provider never comes back.
func TestRetryEnvModelSyncStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	retryEnvModelSync(ctx, time.Millisecond, func(context.Context) error {
		if attempts++; attempts == 2 {
			cancel()
		}
		return errors.New("still down")
	})
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (none after cancel)", attempts)
	}
}

// TestBindDiscoveredModelsKeepsOperatorBindings: a discovered model already
// exposed — verbatim or as the upstream of an alias — is not bound again,
// and no existing binding is touched.
func TestBindDiscoveredModelsKeepsOperatorBindings(t *testing.T) {
	e := inference.Endpoint{Capabilities: []string{
		inference.CapabilityChat,
		inference.ModelCapabilityPrefix + "nice=org/ugly",
		inference.ModelCapabilityPrefix + "plain",
	}}
	models := llm.ModelsResponse{Data: []llm.Model{{ID: "org/ugly"}, {ID: "plain"}, {ID: " new "}, {ID: ""}, {ID: "new"}}}
	if !bindDiscoveredModels(&e, models) {
		t.Fatal("bindDiscoveredModels reported no change, want the new model bound")
	}
	want := []string{
		inference.CapabilityChat,
		inference.ModelCapabilityPrefix + "nice=org/ugly",
		inference.ModelCapabilityPrefix + "plain",
		inference.ModelCapabilityPrefix + "new",
	}
	if !slices.Equal(e.Capabilities, want) {
		t.Fatalf("capabilities = %v, want %v", e.Capabilities, want)
	}
	if bindDiscoveredModels(&e, models) {
		t.Fatal("second bindDiscoveredModels reported a change")
	}
}

func TestParseModelRatesValid(t *testing.T) {
	rates, err := parseModelRates("gpt-4o=2500:10000:1250; gpt-4o-mini=150:600\nclaude-opus=15000:75000")
	if err != nil {
		t.Fatal(err)
	}
	if got := rates["gpt-4o"]; got != (rateCard{Input: 2500, Output: 10000, CachedInput: 1250}) {
		t.Fatalf("gpt-4o card = %+v", got)
	}
	if got := rates["gpt-4o-mini"]; got != (rateCard{Input: 150, Output: 600, CachedInput: 0}) {
		t.Fatalf("gpt-4o-mini card = %+v (cached defaults to 0)", got)
	}
	if got := rates["claude-opus"]; got != (rateCard{Input: 15000, Output: 75000}) {
		t.Fatalf("claude-opus card = %+v", got)
	}
	if rates, err := parseModelRates(""); err != nil || len(rates) != 0 {
		t.Fatalf("empty MODEL_RATES = %v, %v; want no cards", rates, err)
	}
}

func TestParseModelRatesMalformed(t *testing.T) {
	for _, models := range []string{
		"=1:2",        // empty model id
		"gpt-4o:1:2",  // missing '='
		"m=1",         // one component
		"m=1:2:3:4",   // four components
		"m=1:-5",      // negative rate
		"m=1:x",       // non-numeric
		"m=1:2;m=3:4", // duplicate model
	} {
		if _, err := parseModelRates(models); err == nil {
			t.Fatalf("models=%q: want error", models)
		}
	}
}

// TestServeSeedsPricesOnlyWhenAsked: a plain start of the binary binds the
// provider's models and writes no price row, so its models stay unpriced
// until an administrator prices them; the same start with SEED_MODEL_PRICES,
// the way the standalone image runs it, prices them from MODEL_RATES.
func TestServeSeedsPricesOnlyWhenAsked(t *testing.T) {
	db, dsn := testdb.NewWithDSN(t)
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1","object":"model"}]}`))
	}))
	defer router.Close()
	env := map[string]string{
		"INFERENCE_PROVIDER":         "openai_compatible",
		"OPENAI_COMPATIBLE_BASE_URL": router.URL + "/v1",
		"OPENAI_COMPATIBLE_API_KEY":  "router-key",
		"MODEL_RATES":                "m1=1000:2000:500",
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := db.SQL.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
			t.Fatalf("count query: %v", err)
		}
		return n
	}

	plain := testdb.StartApp(t, testdb.StartOpts{DatabaseURL: dsn, Env: env})
	if n := count(`SELECT count(*) FROM inference_endpoints WHERE id = 'openai_compatible' AND capabilities @> '["model:m1"]'::jsonb`); n != 1 {
		t.Fatalf("env endpoints binding m1 after a plain start = %d, want 1\n%s", n, plain.Logs())
	}
	if n := count(`SELECT count(*) FROM billing_prices`); n != 0 {
		t.Fatalf("price rows after a plain start = %d, want 0", n)
	}
	plain.Stop()

	env["SEED_MODEL_PRICES"] = "true"
	seeded := testdb.StartApp(t, testdb.StartOpts{DatabaseURL: dsn, Env: env})
	if n := count(`SELECT count(*) FROM billing_prices WHERE subject_type = 'model' AND subject_id = 'm1'`); n != 14 {
		t.Fatalf("m1 price rows after a seeding start = %d, want 14\n%s", n, seeded.Logs())
	}
	if n := count(`SELECT count(*) FROM billing_prices WHERE capability = $1 AND unit_kind = 'output' AND rate_micros = 2000`,
		inference.CapabilityChat); n != 1 {
		t.Fatalf("m1 chat output rows at the MODEL_RATES rate = %d, want 1", n)
	}
}
