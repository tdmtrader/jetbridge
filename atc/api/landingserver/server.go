// Package landingserver is the landing queue's API (ADR-0011): a team sets a
// queue, submits an entry, reads the queue's status, resumes a paused queue,
// and ejects an entry by hand. The engine is the component; nothing here composes, gates or lands.
package landingserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/api/accessor"
	"github.com/concourse/concourse/atc/db"
)

// maxBodyBytes bounds a queue config or a submission: both are a few lines.
const maxBodyBytes = 1 << 20

type Server struct {
	logger lager.Logger
	queues db.LandingQueueFactory
}

func NewServer(logger lager.Logger, queues db.LandingQueueFactory) *Server {
	return &Server{logger: logger, queues: queues}
}

// SetLandingQueue sets the named queue's config from the YAML body.
func (s *Server) SetLandingQueue(team db.Team) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := s.logger.Session("set-landing-queue")
		name := r.FormValue(":queue_name")
		if !atc.ValidLandingEntryID(name) {
			http.Error(w, "landing queue name is not a safe name", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		config, err := atc.ParseLandingQueueConfig(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		refusal, err := gateTemplatesRefusal(team, config)
		if err != nil {
			logger.Error("failed-to-read-gate-template", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if refusal != "" {
			http.Error(w, refusal, http.StatusBadRequest)
			return
		}
		_, found, err := s.queues.Queue(r.Context(), team.ID(), name)
		if err != nil {
			logger.Error("failed-to-read-landing-queue", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if err := s.queues.SetQueue(r.Context(), team.ID(), name, config); err != nil {
			logger.Error("failed-to-set-landing-queue", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if found {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
	})
}

// SubmitLanding queues an entry. 201 queues it, 200 says the same commit
// was already queued, 409 names an id already taken by another commit.
func (s *Server) SubmitLanding(team db.Team) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := s.logger.Session("submit-landing")
		queue, ok := s.queue(w, r, team)
		if !ok {
			return
		}
		var submission atc.LandingSubmission
		if err := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes)).Decode(&submission); err != nil {
			http.Error(w, "submission: "+err.Error(), http.StatusBadRequest)
			return
		}
		created, err := s.queues.Submit(r.Context(), queue.ID, submission, accessor.GetAccessor(r).UserInfo().DisplayUserId)
		switch {
		case errors.Is(err, db.ErrLandingEntryExists):
			http.Error(w, fmt.Sprintf("entry %q is already queued or settled for another commit", submission.ID), http.StatusConflict)
			return
		case errors.Is(err, db.ErrInvalidLandingSubmission):
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		case err != nil:
			logger.Error("failed-to-submit", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if created {
			w.WriteHeader(http.StatusCreated)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	})
}

// GetLandingQueue is the queue's status: config, entries and the state of
// its landings.
func (s *Server) GetLandingQueue(team db.Team) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := s.logger.Session("get-landing-queue")
		queue, ok := s.queue(w, r, team)
		if !ok {
			return
		}
		status, err := s.queues.Status(r.Context(), queue)
		if err != nil {
			logger.Error("failed-to-read-status", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(status); err != nil {
			logger.Error("failed-to-encode-status", err)
		}
	})
}

// ResumeLandingQueue clears a paused queue: the gate it paused on gets a
// fresh Run with its retry restored. 200 resumed it; 409 says it was not
// paused.
func (s *Server) ResumeLandingQueue(team db.Team) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := s.logger.Session("resume-landing-queue")
		queue, ok := s.queue(w, r, team)
		if !ok {
			return
		}
		resumed, err := s.queues.Resume(r.Context(), queue.ID)
		if err != nil {
			logger.Error("failed-to-resume", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if !resumed {
			http.Error(w, fmt.Sprintf("landing queue %q is not paused", queue.Name), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

// EjectLandingEntry settles an entry as ejected at a person's request,
// naming them and their reason. 200 ejected it, with what that stopped and
// whether the queue resumed; 404 names no such entry; 409 says it is already
// settled, or landing and past stopping.
func (s *Server) EjectLandingEntry(team db.Team) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := s.logger.Session("eject-landing-entry")
		queue, ok := s.queue(w, r, team)
		if !ok {
			return
		}
		entryID := r.FormValue(":entry_id")
		var request atc.LandingEjectRequest
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(body) > 0 {
			if err := json.Unmarshal(body, &request); err != nil {
				http.Error(w, "eject request: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		reason := request.Reason
		if reason != "" {
			normalized, err := db.NormalizeRunCancellationReason(&reason)
			if err != nil {
				http.Error(w, "eject reason: must be at most 512 bytes of UTF-8 without control characters", http.StatusBadRequest)
				return
			}
			reason = *normalized
		}
		requester := accessor.GetAccessor(r).UserInfo().DisplayUserId
		if requester == "" {
			requester = "an unnamed user"
		}
		ejection, err := s.queues.Eject(r.Context(), queue.ID, entryID, requester, reason)
		switch {
		case errors.Is(err, db.ErrLandingEntryNotFound):
			http.Error(w, fmt.Sprintf("landing queue %q has no entry %q", queue.Name, entryID), http.StatusNotFound)
			return
		case errors.Is(err, db.ErrLandingEntrySettled):
			http.Error(w, fmt.Sprintf("entry %q is already settled", entryID), http.StatusConflict)
			return
		case errors.Is(err, db.ErrLandingEntryLanding):
			http.Error(w, fmt.Sprintf("entry %q is landing: its land Run may already be pushing the trunk", entryID), http.StatusConflict)
			return
		case err != nil:
			logger.Error("failed-to-eject", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(atc.LandingEjection{CancelledRuns: len(ejection.CancelledRuns), Resumed: ejection.Resumed}); err != nil {
			logger.Error("failed-to-encode-ejection", err)
		}
	})
}

// gateTemplatesRefusal names the first gate whose template is not a template
// pipeline of the team, or is empty when every gate's is.
func gateTemplatesRefusal(team db.Team, config atc.LandingQueueConfig) (string, error) {
	for i, gate := range config.Gates {
		pipeline, found, err := team.Pipeline(atc.PipelineRef{Name: gate.Template})
		if err != nil {
			return "", err
		}
		if !found {
			return fmt.Sprintf("landing queue config: gates[%d].template %q is not a pipeline of team %s; set the template first", i, gate.Template, team.Name()), nil
		}
		if !pipeline.Template() {
			return fmt.Sprintf("landing queue config: gates[%d].template %q is a pipeline, not a template", i, gate.Template), nil
		}
	}
	return "", nil
}

func (s *Server) queue(w http.ResponseWriter, r *http.Request, team db.Team) (db.LandingQueue, bool) {
	queue, found, err := s.queues.Queue(r.Context(), team.ID(), r.FormValue(":queue_name"))
	if err != nil {
		s.logger.Error("failed-to-read-landing-queue", err)
		w.WriteHeader(http.StatusInternalServerError)
		return db.LandingQueue{}, false
	}
	if !found {
		w.WriteHeader(http.StatusNotFound)
		return db.LandingQueue{}, false
	}
	return queue, true
}
