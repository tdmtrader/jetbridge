package jetbridge

import (
	"errors"
	"net/http"
	"testing"

	"github.com/concourse/concourse/hangar/output"
)

// Unwrap is the inverse of the daemon's writeError: each status a caller acts
// on recovers its leaf sentinel, and a status the daemon never answers
// recovers none.
func TestOutputControlRefusalUnwrapsEachStatus(t *testing.T) {
	sentinels := []error{
		output.ErrUnauthorized, output.ErrNotFound, output.ErrConflict,
		output.ErrPublishInProgress, output.ErrSealInProgress, output.ErrSealUnconfirmed,
		output.ErrIncomplete, output.ErrUnsupportedProtocol, output.ErrInfrastructure,
	}
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{http.StatusForbidden, "", output.ErrUnauthorized},
		{http.StatusUnauthorized, "", output.ErrUnauthorized},
		{http.StatusNotFound, "", output.ErrNotFound},
		{http.StatusConflict, "", output.ErrConflict},
		{http.StatusAccepted, `{"state":"publishing"}`, output.ErrPublishInProgress},
		{http.StatusAccepted, `{"state":"sealing"}`, output.ErrSealInProgress},
		{http.StatusPreconditionFailed, "", output.ErrSealUnconfirmed},
		{http.StatusBadRequest, "", output.ErrIncomplete},
		{http.StatusNotAcceptable, "", output.ErrUnsupportedProtocol},
		{http.StatusServiceUnavailable, "", output.ErrInfrastructure},
		{http.StatusInternalServerError, "", nil},
		{http.StatusTeapot, "", nil},
	} {
		var err error = &OutputControlRefusal{Operation: "seal", status: tc.status, Body: tc.body}
		for _, sentinel := range sentinels {
			if got, want := errors.Is(err, sentinel), sentinel == tc.want; got != want {
				t.Errorf("%d %q: errors.Is(%v)=%v, want %v", tc.status, tc.body, sentinel, got, want)
			}
		}
	}
}
