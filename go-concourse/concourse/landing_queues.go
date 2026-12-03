package concourse

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/go-concourse/concourse/internal"
	"github.com/tedsuo/rata"
)

// ErrLandingEntryConflict is the server's 409: the entry id is already queued
// or settled for another commit.
var ErrLandingEntryConflict = errors.New("landing entry is already queued or settled for another commit")

// SetLandingQueue sets the named queue from its YAML. It reports whether the
// queue was created rather than replaced.
func (team *team) SetLandingQueue(queueName string, config []byte) (bool, error) {
	params := rata.Params{"team_name": team.Name(), "queue_name": queueName}
	var response internal.Response
	err := team.connection.Send(internal.Request{
		RequestName: atc.SetLandingQueue, Params: params, Body: bytes.NewReader(config),
		Header: http.Header{"Content-Type": {"application/x-yaml"}},
	}, &response)
	if err != nil {
		return false, err
	}
	return response.Created, nil
}

// SubmitLanding queues an entry. It reports whether the entry was created;
// false means the same commit was already queued.
func (team *team) SubmitLanding(queueName string, submission atc.LandingSubmission) (bool, error) {
	body, err := json.Marshal(submission)
	if err != nil {
		return false, err
	}
	params := rata.Params{"team_name": team.Name(), "queue_name": queueName}
	var response internal.Response
	err = team.connection.Send(internal.Request{
		RequestName: atc.SubmitLanding, Params: params, Body: bytes.NewReader(body),
		Header: http.Header{"Content-Type": {"application/json"}},
	}, &response)
	var unexpected internal.UnexpectedResponseError
	if errors.As(err, &unexpected) && unexpected.StatusCode == http.StatusConflict {
		return false, fmt.Errorf("%w: %s", ErrLandingEntryConflict, unexpected.Body)
	}
	if err != nil {
		return false, err
	}
	return response.Created, nil
}

// LandingQueue reads the queue's status. False means no such queue.
func (team *team) LandingQueue(queueName string) (atc.LandingQueueStatus, bool, error) {
	var status atc.LandingQueueStatus
	params := rata.Params{"team_name": team.Name(), "queue_name": queueName}
	err := team.connection.Send(internal.Request{RequestName: atc.GetLandingQueue, Params: params}, &internal.Response{Result: &status})
	switch err.(type) {
	case nil:
		return status, true, nil
	case internal.ResourceNotFoundError:
		return status, false, nil
	default:
		return status, false, err
	}
}

// ErrLandingQueueNotFound is the server's 404 for a queue that is not set.
var ErrLandingQueueNotFound = errors.New("landing queue not found")

// ResumeLandingQueue clears a paused queue. False means it was not paused.
func (team *team) ResumeLandingQueue(queueName string) (bool, error) {
	params := rata.Params{"team_name": team.Name(), "queue_name": queueName}
	err := team.connection.Send(internal.Request{RequestName: atc.ResumeLandingQueue, Params: params}, nil)
	var unexpected internal.UnexpectedResponseError
	var notFound internal.ResourceNotFoundError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &unexpected) && unexpected.StatusCode == http.StatusConflict:
		return false, nil
	case errors.As(err, &notFound):
		return false, ErrLandingQueueNotFound
	default:
		return false, err
	}
}

// ErrLandingEntryNotFound is the server's 404 for an eject: the queue, or
// its entry, is not there.
var ErrLandingEntryNotFound = errors.New("landing entry not found")

// ErrLandingEntryNotEjectable is the server's 409 for an eject: the entry is
// already settled, or landing.
var ErrLandingEntryNotEjectable = errors.New("landing entry cannot be ejected")

// EjectLandingEntry settles an entry as ejected, naming the reason.
func (team *team) EjectLandingEntry(queueName, entryID, reason string) (atc.LandingEjection, error) {
	var ejection atc.LandingEjection
	body, err := json.Marshal(atc.LandingEjectRequest{Reason: reason})
	if err != nil {
		return ejection, err
	}
	params := rata.Params{"team_name": team.Name(), "queue_name": queueName, "entry_id": entryID}
	err = team.connection.Send(internal.Request{
		RequestName: atc.EjectLandingEntry, Params: params, Body: bytes.NewReader(body),
		Header: http.Header{"Content-Type": {"application/json"}},
	}, &internal.Response{Result: &ejection})
	var unexpected internal.UnexpectedResponseError
	var notFound internal.ResourceNotFoundError
	switch {
	case err == nil:
		return ejection, nil
	case errors.As(err, &unexpected) && unexpected.StatusCode == http.StatusConflict:
		return ejection, fmt.Errorf("%w: %s", ErrLandingEntryNotEjectable, strings.TrimSpace(unexpected.Body))
	case errors.As(err, &notFound):
		return ejection, ErrLandingEntryNotFound
	default:
		return ejection, err
	}
}
