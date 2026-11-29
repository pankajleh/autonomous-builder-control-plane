//go:build !linux

package runadmission

import (
	"context"

	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

// ResumeRun is unsupported off Linux, where the protected-directory admission
// substrate and the repository execution lease are unavailable.
func (c *Controller) ResumeRun(context.Context, string) error {
	return serviceapi.ErrAdmissionUnavailable
}

// RunDispatchFacts is unsupported off Linux.
func (c *Controller) RunDispatchFacts(string) (runctl.BuilderCandidate, error) {
	return runctl.BuilderCandidate{}, serviceapi.ErrAdmissionUnavailable
}

func dispatchFactsOf(AdmissionBindingV1) (runctl.BuilderCandidate, error) {
	return runctl.BuilderCandidate{}, serviceapi.ErrAdmissionUnavailable
}
