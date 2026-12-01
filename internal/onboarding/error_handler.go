package onboarding

import (
	"context"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/rs/zerolog"
)

// JobErrorHandler logs every failed River job attempt. River logs job errors at
// Info since v0.33, and its default logger only prints Warn and above, so a failed
// verify or mint attempt would otherwise print nothing.
type JobErrorHandler struct {
	logger zerolog.Logger
}

func NewJobErrorHandler(logger zerolog.Logger) *JobErrorHandler {
	return &JobErrorHandler{logger: logger}
}

// HandleError logs the failed attempt: Warn while the job will be retried, Error on
// its last attempt. It leaves the retry schedule alone.
func (h *JobErrorHandler) HandleError(_ context.Context, job *rivertype.JobRow, err error) *river.ErrorHandlerResult {
	h.jobEvent(job).Err(err).Msg("River job attempt failed")
	return nil
}

// HandlePanic logs a panicking attempt like a failed one, with its stack trace.
func (h *JobErrorHandler) HandlePanic(_ context.Context, job *rivertype.JobRow, panicVal any, trace string) *river.ErrorHandlerResult {
	h.jobEvent(job).Interface("panic", panicVal).Str("trace", trace).Msg("River job attempt panicked")
	return nil
}

func (h *JobErrorHandler) jobEvent(job *rivertype.JobRow) *zerolog.Event {
	event := h.logger.Warn()
	// job.State is still running here, even on the last attempt.
	if job.Attempt >= job.MaxAttempts {
		event = h.logger.Error()
	}
	return event.Int64("jobId", job.ID).
		Str("jobKind", job.Kind).
		Int("attempt", job.Attempt).
		Int("maxAttempts", job.MaxAttempts)
}
