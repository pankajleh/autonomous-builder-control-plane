package capacity

import (
	"errors"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/readmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

// NewStates answers the read model capacity reads a run's state with. It is the read model GET /v1/runs/{run} uses,
// with one difference: a run's ledger is read as its whole lines, without the lock the run takes to append to it
// (ledger.ReadOnlyJSONLLedger.WholeLines), and outside the service root's shared snapshot slots, which runs take too.
// A count reads one ledger at a time, so it never holds more than one ledger image.
func NewStates(catalog readmodel.CatalogReader, signer *serviceapi.CursorSigner) (*readmodel.Service, error) {
	return readmodel.NewService(readmodel.Config{Catalog: catalog, CursorSigner: signer, OpenReadOnlyLedger: openWholeLines})
}

// openWholeLines opens a run's registered ledger as the read model does, checked against the catalog's generation.
func openWholeLines(path string, generation ledger.PhysicalGeneration) (readmodel.ExistingReadOnlyLedger, error) {
	if !generation.Valid() {
		return nil, errors.New("a registered ledger generation is required")
	}
	reader, err := ledger.OpenRegisteredReadOnlyJSONLLedger(path, generation)
	if err != nil {
		return nil, err
	}
	return wholeLinesLedger{reader}, nil
}

// wholeLinesLedger is a read-only ledger whose Snapshot is its whole lines, read without the ledger's lock.
type wholeLinesLedger struct{ *ledger.ReadOnlyJSONLLedger }

func (l wholeLinesLedger) Snapshot() ([]byte, string, error) { return l.WholeLines() }
