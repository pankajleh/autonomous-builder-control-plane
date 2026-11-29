// Package activitytest holds fixtures for the tests of packages that read the activity store, such as
// internal/relocation. Only tests import it, so ABCP itself cannot write a provider proof from outside the collector
// (activity's collectBatch and Store.saveProof).
package activitytest
