package main

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"enclava-go/internal/billing"
	"enclava-go/internal/inference"
	"enclava-go/internal/llm"
	"enclava-go/internal/store/postgres"
)

// envModelSyncRetry spaces the retries of a startup model sync that failed —
// the instance boots without its provider and converges once it answers.
const envModelSyncRetry = 30 * time.Second

// seedPriceCurrency is the currency of seeded price rows: the default the
// pricing API applies to a price written without one.
const seedPriceCurrency = "USD"

// rateCard is one model's token rates in currency micros per 1,000,000
// tokens.
type rateCard struct {
	Input, Output, CachedInput int64
}

// provisioner makes the env-configured provider usable on arrival, as the
// standalone image asks at startup (SEED_MODEL_PRICES): it binds the models
// the provider reports on the env endpoint record and writes the MODEL-level
// price rows the shared executor's admission requires. Extracted from
// serve() so the wiring is testable; every step is idempotent, so each
// start converges instead of duplicating or rewriting rows.
type provisioner struct {
	provider         llm.Provider
	endpoints        *postgres.EndpointsRepo
	billingRepo      *postgres.BillingRepo
	billingSvc       *billing.Service
	rates            map[string]rateCard
	discoveryTimeout time.Duration
}

// syncEnvModels discovers the env provider's models, binds the new ones on
// its endpoint record and seeds their price rows. A failed discovery writes
// nothing and returns the error for the caller to retry.
func (p *provisioner) syncEnvModels(ctx context.Context, tenantID, endpointID string) error {
	mctx, cancel := context.WithTimeout(ctx, p.discoveryTimeout)
	models, err := p.provider.ListModels(mctx)
	cancel()
	if err != nil {
		return fmt.Errorf("model discovery: %w", err)
	}
	e, err := p.endpoints.Get(ctx, tenantID, endpointID)
	if err != nil {
		return err
	}
	if bindDiscoveredModels(&e, models) {
		if err := p.endpoints.Update(ctx, e); err != nil {
			return err
		}
	}
	return p.seedModelPrices(ctx, tenantID, e)
}

// bindDiscoveredModels adds a "model:<id>" binding for every discovered
// model the endpoint does not expose yet — as an alias or as the upstream id
// of one — and reports whether it added any. Existing bindings are never
// removed or rewritten.
func bindDiscoveredModels(e *inference.Endpoint, models llm.ModelsResponse) bool {
	bound := map[string]struct{}{}
	for _, c := range e.Capabilities {
		if binding, ok := strings.CutPrefix(c, inference.ModelCapabilityPrefix); ok {
			alias, upstream, _ := strings.Cut(binding, "=")
			bound[alias] = struct{}{}
			bound[upstream] = struct{}{}
		}
	}
	added := false
	for _, m := range models.Data {
		id := strings.TrimSpace(m.ID)
		if _, ok := bound[id]; ok || id == "" {
			continue
		}
		bound[id] = struct{}{}
		e.Capabilities = append(e.Capabilities, inference.ModelCapabilityPrefix+id)
		added = true
	}
	return added
}

// seedModelPrices writes the MODEL-level rows the shared executor's
// admission requires per billed unit (INF-02): reserve checks the endpoint
// first and falls back to the model's price set, and a model that prices
// nothing refuses dispatch. The rate comes from the parsed MODEL_RATES cards
// — a model without a card gets rate-0 rows so admission passes (behind a
// router that is the cost authority these prices are an internal meter).
// Endpoint-level rows are never seeded: they would shadow the model rates.
// Idempotent per (model, capability): a subject with any price row is
// already priced and is left exactly as it is — price rows are immutable.
func (p *provisioner) seedModelPrices(ctx context.Context, tenantID string, e inference.Endpoint) error {
	if !e.Enabled {
		return nil
	}
	now := time.Now().UTC()
	for _, model := range advertisedModels(e) {
		card := p.rates[model]
		for _, capability := range e.Capabilities {
			// Model bindings and unpriced capabilities require no units.
			units := inference.RequiredUnits(capability)
			if len(units) == 0 {
				continue
			}
			prices, err := p.billingSvc.LatestPrices(ctx, tenantID, billing.PriceSubjectModel, model, capability, now)
			if err != nil {
				return err
			}
			if len(prices) > 0 {
				continue
			}
			batch := make([]billing.PriceWrite, 0, len(units))
			for _, u := range units {
				var rate int64
				switch u {
				case billing.UnitInput:
					rate = card.Input
				case billing.UnitOutput:
					rate = card.Output
				case billing.UnitCachedInput:
					rate = card.CachedInput
				}
				batch = append(batch, billing.PriceWrite{
					ID: "price_model_" + sanitizePriceIDPart(model) + "_" + sanitizePriceIDPart(capability) + "_" + string(u),
					Price: billing.Price{
						SubjectType: billing.PriceSubjectModel, SubjectID: model,
						Capability: capability, Unit: u,
						RateMicros: rate, UnitQuantity: 1_000_000,
						Currency: seedPriceCurrency, EffectiveFrom: now,
					},
					ActorID:       "platform",
					EffectiveFrom: now,
				})
			}
			if err := p.billingRepo.PutPrices(ctx, tenantID, batch); err != nil {
				return err
			}
		}
	}
	return nil
}

// retryEnvModelSync repeats sync every interval until it succeeds or ctx
// ends — the follow-up to a startup sync that failed.
func retryEnvModelSync(ctx context.Context, interval time.Duration, sync func(context.Context) error) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		err := sync(ctx)
		if err == nil {
			log.Printf("env endpoint model sync succeeded")
			return
		}
		if ctx.Err() != nil {
			return
		}
		log.Printf("env endpoint model sync failed: %v", err)
	}
}

// parseModelRates parses the operator-set MODEL_RATES rate cards: a list of
// "modelId=input:output[:cached]" entries separated by ';', ',' or newlines.
// Values are currency micros per 1,000,000 tokens.
func parseModelRates(models string) (map[string]rateCard, error) {
	rates := map[string]rateCard{}
	for _, entry := range strings.FieldsFunc(models, func(r rune) bool {
		return r == ';' || r == ',' || r == '\n'
	}) {
		entry = strings.TrimSpace(entry)
		id, spec, ok := strings.Cut(entry, "=")
		id = strings.TrimSpace(id)
		if !ok || id == "" {
			return nil, fmt.Errorf("malformed model rate %q", entry)
		}
		if _, dup := rates[id]; dup {
			return nil, fmt.Errorf("duplicate model rate %q", id)
		}
		card, err := parseRateCard(spec)
		if err != nil {
			return nil, fmt.Errorf("model rate %q: %w", entry, err)
		}
		rates[id] = card
	}
	return rates, nil
}

// parseRateCard parses "input:output[:cached]" — two or three
// colon-separated non-negative micros-per-million values.
func parseRateCard(spec string) (rateCard, error) {
	parts := strings.Split(strings.TrimSpace(spec), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return rateCard{}, fmt.Errorf("want input:output[:cached], got %q", spec)
	}
	var card rateCard
	for i, p := range parts {
		v, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil || v < 0 {
			return rateCard{}, fmt.Errorf("rate %q is not a non-negative integer", p)
		}
		switch i {
		case 0:
			card.Input = v
		case 1:
			card.Output = v
		default:
			card.CachedInput = v
		}
	}
	return card, nil
}

// advertisedModels collects the upstream model ids an endpoint exposes
// through its "model:" capability bindings. Reserve prices the upstream half
// of "model:<alias>=<upstream>", so the price subject is the same id the
// executor looks up.
func advertisedModels(e inference.Endpoint) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, cap := range e.Capabilities {
		binding, ok := strings.CutPrefix(cap, inference.ModelCapabilityPrefix)
		if !ok {
			continue
		}
		model := binding
		if _, upstream, found := strings.Cut(binding, "="); found {
			model = upstream
		}
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		if _, dup := seen[model]; !dup {
			seen[model] = struct{}{}
			out = append(out, model)
		}
	}
	return out
}

// sanitizePriceIDPart folds a model or capability name into the
// [A-Za-z0-9_-] alphabet price ids use.
func sanitizePriceIDPart(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '_', r == '-':
			return r
		}
		return '_'
	}, s)
}
