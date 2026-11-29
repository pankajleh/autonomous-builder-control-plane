//go:build linux

package activity

import (
	"testing"
	"time"
)

// Markers are kept once per identity. A run whose provider proofs relocate-provider-proofs translated records a later
// provider-integrity failure as a marker of its own, so it is never folded into the marker the move left, which the
// preview resolver may accept; every other run keeps its one marker, as before.
func TestAProviderIntegrityFailureAfterATranslationIsAMarkerOfItsOwn(t *testing.T) {
	s := &Service{store: newStore(t), now: func() time.Time { return testTime }}
	translated, other := "admission-translated", "admission-other"
	if key := s.providerIntegrityKey(translated); key != "provider-integrity" {
		t.Fatal("with no relocation ledger read, a run's key:", key)
	}
	s.SetTranslatedRuns(func(run string) bool { return run == translated })
	registration := jsonDigest("registration")
	for _, run := range []string{translated, other} {
		// The marker the move left, recorded before the translation by a collector that knew of none.
		if err := s.appendUnknown(run, registration, "provider-integrity", ProviderIntegrityTitle); err != nil {
			t.Fatal(err)
		}
		// A failure after the translation, as collect records it.
		if err := s.appendUnknown(run, registration, s.providerIntegrityKey(run), ProviderIntegrityTitle); err != nil {
			t.Fatal(err)
		}
	}
	events, _, _, err := s.store.read(translated, registration, 0, 10)
	if err != nil || len(events) != 2 || events[0].ActivityID != ProviderIntegrityID(translated) ||
		events[1].ActivityID != ProviderIntegrityAfterTranslationID(translated) || events[1].Ordinal <= events[0].Ordinal ||
		events[0].SourceDigest != ProviderIntegritySource(translated) || events[1].Title != ProviderIntegrityTitle {
		t.Fatalf("a translated run's markers: %+v %v", events, err)
	}
	events, _, _, err = s.store.read(other, registration, 0, 10)
	if err != nil || len(events) != 1 || events[0].ActivityID != ProviderIntegrityID(other) {
		t.Fatalf("another run's markers: %+v %v", events, err)
	}
}
