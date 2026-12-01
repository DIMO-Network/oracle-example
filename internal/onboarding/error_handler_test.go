package onboarding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/riverqueue/river/rivertype"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestJobErrorHandlerLogsEveryKindAndAttempt(t *testing.T) {
	tests := []struct {
		name          string
		kind          string
		attempt       int
		maxAttempts   int
		expectedLevel string
	}{
		{name: "verify will retry", kind: VerifyArgs{}.Kind(), attempt: 1, maxAttempts: 25, expectedLevel: "warn"},
		{name: "verify out of attempts", kind: VerifyArgs{}.Kind(), attempt: 25, maxAttempts: 25, expectedLevel: "error"},
		{name: "mint has one attempt", kind: OnboardingArgs{}.Kind(), attempt: 1, maxAttempts: 1, expectedLevel: "error"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			handler := NewJobErrorHandler(zerolog.New(&logs))

			job := &rivertype.JobRow{ID: 7, Kind: tt.kind, Attempt: tt.attempt, MaxAttempts: tt.maxAttempts}
			require.Nil(t, handler.HandleError(context.Background(), job, errors.New("boom")))

			var line map[string]any
			require.NoError(t, json.Unmarshal(logs.Bytes(), &line))
			require.Equal(t, tt.expectedLevel, line["level"])
			require.Equal(t, tt.kind, line["jobKind"])
			require.EqualValues(t, 7, line["jobId"])
			require.EqualValues(t, tt.attempt, line["attempt"])
			require.EqualValues(t, tt.maxAttempts, line["maxAttempts"])
			require.Equal(t, "boom", line["error"])
		})
	}

	t.Run("panic", func(t *testing.T) {
		var logs bytes.Buffer
		handler := NewJobErrorHandler(zerolog.New(&logs))

		job := &rivertype.JobRow{ID: 8, Kind: OnboardingArgs{}.Kind(), Attempt: 1, MaxAttempts: 1}
		require.Nil(t, handler.HandlePanic(context.Background(), job, "nil pointer", "trace"))

		var line map[string]any
		require.NoError(t, json.Unmarshal(logs.Bytes(), &line))
		require.Equal(t, "error", line["level"])
		require.Equal(t, "nil pointer", line["panic"])
	})
}
