package serviceapi

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	// CapacitySchemaV1 is CapacityV1's schema version.
	CapacitySchemaV1 = 1
	// MaxCapacityRepositorySlots is the most slots one repository has: abcp serve's --parallel-runs is 1 to 8.
	MaxCapacityRepositorySlots = 8
	// MaxCapacityRepositories is the most repositories there are: one for each of at most 64 admission profiles.
	MaxCapacityRepositories = 64
	// MaxCapacityLocalSlots is the most slots.local can be.
	MaxCapacityLocalSlots = MaxCapacityRepositorySlots * MaxCapacityRepositories
)

var errInvalidCapacity = errors.New("invalid capacity answer")

// CapacityV1 answers GET /v1/capacity (docs/plans/capacity-read.md): how many run slots are taken, how many builds
// wait, and how many slots there are, as counted at At. It is the source of a gauge read about once a minute. Running
// and the free slots make up Slots.Local.
type CapacityV1 struct {
	SchemaVersion int `json:"schema_version"`
	// At is when the counts were taken (RFC 3339, UTC); an answer is kept for at most 5 seconds.
	At    string          `json:"at"`
	Slots CapacitySlotsV1 `json:"slots"`
	// Running counts the run slots held: a build holds its slot from before its setup until its builder exits. A run
	// in the shared checkout (none that abcp serve launches) holds every slot.
	Running int `json:"running"`
	// WaitingForSlot counts the live runs without a slot that take one next: a new build (RUN_CREATED), and a build
	// starting again after a stop, a decision or a failed first attempt.
	WaitingForSlot int `json:"waiting_for_slot"`
	// QueuedForCause counts the admissions queued for a passing cause (R7), not yet launched.
	QueuedForCause int `json:"queued_for_cause"`
	// OldestWaitSeconds is the age at At of the oldest run waiting for a slot or queued for a cause; 0 when none.
	OldestWaitSeconds int64 `json:"oldest_wait_seconds"`
	// Unknown counts the live runs without a slot, and the queue entries, whose state could not be read: they are
	// never counted as waiting.
	Unknown int `json:"unknown"`
	// Repositories is the same counts for each product repository the profiles build in, by key. Each repository's
	// builds use only its own slots. The totals above also count what belongs to no repository of the profiles (a run
	// registered for another one, a queue entry or an unreadable run whose repository is not known).
	Repositories []CapacityRepositoryV1 `json:"repositories"`
}

// CapacityRepositoryV1 is one product repository's counts. Key is the SHA-256 of its repository identity, as a run's
// registration and GET /v1/runs (repository_identity_digest) name it; never a path.
type CapacityRepositoryV1 struct {
	Key               string `json:"key"`
	Slots             int    `json:"slots"`
	Running           int    `json:"running"`
	WaitingForSlot    int    `json:"waiting_for_slot"`
	QueuedForCause    int    `json:"queued_for_cause"`
	OldestWaitSeconds int64  `json:"oldest_wait_seconds"`
	Unknown           int    `json:"unknown"`
}

// ValidCapacityRepositoryKey reports whether key is a lower-case SHA-256 in hexadecimal.
func ValidCapacityRepositoryKey(key string) bool { return isLowerSHA256(key) }

// CapacitySlotsV1 is how many builds may run at once: on this host (abcp serve's --parallel-runs for each product
// repository), and on builder hosts (none yet).
type CapacitySlotsV1 struct {
	Local    int `json:"local"`
	Builders int `json:"builders"`
}

// CapacityReader answers GET /v1/capacity. It only reads: it writes nothing and takes no lock a run waits on.
type CapacityReader interface {
	Capacity(context.Context) (CapacityV1, error)
}

// capacity answers any authenticated principal, as GET /v1/runs does: a GET with no query and no body.
func (s *Server) capacity(writer http.ResponseWriter, request *http.Request, requestID string) {
	if request.Method != http.MethodGet {
		writer.Header().Set("Allow", http.MethodGet)
		s.writeError(writer, http.StatusMethodNotAllowed, ErrorV1{Code: "method_not_allowed", Message: "method not allowed", RequestID: requestID})
		return
	}
	if !requestBodyEmpty(request) || request.URL.RawQuery != "" {
		s.writeError(writer, http.StatusBadRequest, ErrorV1{Code: "invalid_request", Message: "invalid capacity request", RequestID: requestID})
		return
	}
	if s.reserved.Capacity == nil {
		s.writeError(writer, http.StatusNotImplemented, ErrorV1{Code: "unsupported_capability", Message: "capacity is not available", RequestID: requestID})
		return
	}
	answer, err := s.reserved.Capacity.Capacity(request.Context())
	if err != nil {
		s.writeError(writer, http.StatusServiceUnavailable, ErrorV1{Code: "capacity_unavailable", Message: "capacity is unavailable", RequestID: requestID, Retryable: true})
		return
	}
	if ValidateCapacityV1(answer) != nil {
		s.writeDependencyError(writer, requestID, ErrInternalDurableSubstrate)
		return
	}
	s.writeJSON(writer, http.StatusOK, answer)
}

// ValidateCapacityV1 checks an answer before it leaves: schema 1, a UTC time, local slots and no builder slots yet, no
// negative count, no more slots running than there are, and repositories sorted by key that add up to the totals.
func ValidateCapacityV1(answer CapacityV1) error {
	at, err := time.Parse(time.RFC3339, answer.At)
	if answer.SchemaVersion != CapacitySchemaV1 || err != nil || answer.At != at.UTC().Format(time.RFC3339) {
		return errInvalidCapacity
	}
	if answer.Slots.Local < 1 || answer.Slots.Local > MaxCapacityLocalSlots || answer.Slots.Builders != 0 {
		return errInvalidCapacity
	}
	if answer.Running < 0 || answer.Running > answer.Slots.Local || answer.WaitingForSlot < 0 || answer.QueuedForCause < 0 ||
		answer.OldestWaitSeconds < 0 || answer.Unknown < 0 {
		return errInvalidCapacity
	}
	// Every slot is one repository's, so the repositories' slots and running add up to the totals; their other counts
	// are at most the totals'.
	if len(answer.Repositories) == 0 || len(answer.Repositories) > MaxCapacityRepositories {
		return errInvalidCapacity
	}
	var sum CapacityRepositoryV1
	for index, repository := range answer.Repositories {
		if !ValidCapacityRepositoryKey(repository.Key) || (index > 0 && repository.Key <= answer.Repositories[index-1].Key) ||
			repository.Slots < 1 || repository.Running < 0 || repository.Running > repository.Slots || repository.WaitingForSlot < 0 ||
			repository.QueuedForCause < 0 || repository.OldestWaitSeconds < 0 || repository.OldestWaitSeconds > answer.OldestWaitSeconds ||
			repository.Unknown < 0 {
			return errInvalidCapacity
		}
		sum.Slots += repository.Slots
		sum.Running += repository.Running
		sum.WaitingForSlot += repository.WaitingForSlot
		sum.QueuedForCause += repository.QueuedForCause
		sum.Unknown += repository.Unknown
	}
	if sum.Slots != answer.Slots.Local || sum.Running != answer.Running || sum.WaitingForSlot > answer.WaitingForSlot ||
		sum.QueuedForCause > answer.QueuedForCause || sum.Unknown > answer.Unknown {
		return errInvalidCapacity
	}
	return nil
}
