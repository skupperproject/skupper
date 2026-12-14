package secrets_test

import (
	"reflect"
	"testing"

	"github.com/skupperproject/skupper/internal/kube/secrets"
	"github.com/skupperproject/skupper/internal/qdr"
)

func TestTLSRevisionRestart(t *testing.T) {
	stored := fixtureTlsSecret("test-tls", "testing")
	stored.Annotations[tlsProfKey] = `[{"profileName":"test-tls","ordinal":8}]`
	profiles := map[string]qdr.SslProfile{
		"test-tls": fixtureSslProfile("test-tls", "/unused", 7, 6, false),
	}
	plan := func() map[string]qdr.SslProfile {
		t.Helper()
		before := stored.DeepCopy()
		updated, next, err := secrets.PlanTLSProfiles(stored, profiles, 2)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(stored, before) {
			t.Fatal("mutated Secret observation")
		}
		stored = updated
		return next
	}
	// The legacy 8/7 boundary is ambiguous without a content association.
	profiles = plan()
	if got := profiles["test-tls"].Ordinal; got != 9 {
		t.Fatalf("legacy recovery = %d, want 9", got)
	}
	profiles = plan()
	if got := profiles["test-tls"].Ordinal; got != 9 {
		t.Fatalf("settled restart = %d, want 9", got)
	}
	stored.Data["tls.crt"] = []byte("rotated certificate")
	// Persist revision 10, then interrupt before publishing its configuration.
	staged := plan()
	if staged["test-tls"].Ordinal != 10 || profiles["test-tls"].Ordinal != 9 {
		t.Fatal("planning changed the previously published profile")
	}
	profiles = plan()
	if got := profiles["test-tls"]; got.Ordinal != 10 || got.OldestValidOrdinal != 8 {
		t.Fatalf("partial-write recovery = %+v, want ordinal 10 / oldest 8", got)
	}
	// Withdrawal does not discard the durable association.
	updated, _, err := secrets.PlanTLSProfiles(stored, nil, 2)
	if err != nil || !reflect.DeepEqual(updated, stored) {
		t.Fatalf("withdrawal discarded association: %v", err)
	}
	profiles = plan()
	if got := profiles["test-tls"].Ordinal; got != 10 {
		t.Fatalf("reintroduced profile = %d, want 10", got)
	}
	profile := profiles["test-tls"]
	profile.Ordinal, profile.OldestValidOrdinal = 12, 11
	profiles["test-tls"] = profile
	profiles = plan()
	if got := profiles["test-tls"]; got.Ordinal != 13 || got.OldestValidOrdinal != 11 {
		t.Fatalf("newer observed configuration was not reserved: %+v", got)
	}
}
