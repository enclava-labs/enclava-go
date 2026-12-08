package postgres_test

import (
	"context"
	"fmt"
	"testing"

	"enclava-go/internal/auth"
	"enclava-go/internal/store/postgres"
	"enclava-go/internal/testdb"
)

// A bounded prefix window let one tenant's keys hide another tenant's: fifty
// same-prefix rows created earlier, in any tenant, pushed a later key out of
// the candidate set for good and it could never authenticate. The locator
// matches the digest instead, however crowded the prefix is.
func TestFindKeyCandidatesIgnoresPrefixCrowding(t *testing.T) {
	db := testdb.New(t)
	repo := postgres.NewIdentityRepo(db)
	ctx := context.Background()
	all := auth.EncodeAllowlist(nil, true)
	const prefix = "enc_ab12"
	key := func(id string, n int) auth.APIKeyRecord {
		return auth.APIKeyRecord{
			ID: id, Name: id, KeyPrefix: prefix,
			KeyHash: fmt.Sprintf("%064x", n), KeyHashAlgo: auth.HashAlgoSHA256,
			Scopes: all, AllowedModels: all, AllowedTemplates: all, AllowedChatbots: all,
			AllowedAgents: all, AllowedEndpoints: all, AllowedIPs: all,
		}
	}

	crowd := testdb.SeedTenant(t, db, "prefix-crowd")
	crowdOwner := testdb.SeedUser(t, db, crowd, "crowd@example.com", nil)
	for i := range 80 {
		k := key(fmt.Sprintf("key_crowd_%03d", i), i+1)
		k.TenantID, k.OwnerUserID = crowd, crowdOwner.ID
		if err := repo.CreateAPIKey(ctx, crowd, k); err != nil {
			t.Fatalf("crowd key %d: %v", i, err)
		}
	}
	victim := testdb.SeedTenant(t, db, "prefix-victim")
	victimOwner := testdb.SeedUser(t, db, victim, "victim@example.com", nil)
	victimKey := key("key_victim", 999)
	victimKey.TenantID, victimKey.OwnerUserID = victim, victimOwner.ID
	if err := repo.CreateAPIKey(ctx, victim, victimKey); err != nil {
		t.Fatal(err)
	}

	got, err := repo.FindKeyCandidates(ctx, prefix, []string{victimKey.KeyHash})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "key_victim" || got[0].TenantID != victim {
		t.Fatalf("candidates for the victim's digest = %+v, want exactly key_victim in tenant %s", got, victim)
	}
	// A digest no row holds returns nothing; an older crowd key is still found.
	if got, err := repo.FindKeyCandidates(ctx, prefix, []string{fmt.Sprintf("%064x", 1)}); err != nil || len(got) != 1 || got[0].ID != "key_crowd_000" {
		t.Fatalf("candidates for a crowd digest = (%+v, %v), want key_crowd_000", got, err)
	}
	if got, err := repo.FindKeyCandidates(ctx, prefix, []string{fmt.Sprintf("%064x", 1_000)}); err != nil || len(got) != 0 {
		t.Fatalf("candidates for an unknown digest = (%+v, %v), want none", got, err)
	}
}
