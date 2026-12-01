/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestCheckPreflight_ValidationAndRedaction(t *testing.T) {
	t.Run("reports config failure when required fields are missing", func(t *testing.T) {
		report, err := CheckPreflight(context.Background(), ConsumerConfig{})
		require.NoError(t, err)
		require.NotNil(t, report)
		assert.False(t, report.OK)
		require.NotEmpty(t, report.Checks)
		assert.Equal(t, "config", report.Checks[0].Name)
		assert.Equal(t, preflightFail, report.Checks[0].Status)
	})

	t.Run("reports unreachable source and target without leaking credentials", func(t *testing.T) {
		report, err := CheckPreflight(context.Background(), ConsumerConfig{
			SourceDSN: "postgres://postgres:supersecret@127.0.0.1:1/appdb?sslmode=disable",
			TargetDSN: "postgres://postgres:othersecret@127.0.0.1:1/appdb?sslmode=disable",
			MaskingConfig: &models.MaskingConfig{
				Version:         "1",
				NewColumnPolicy: models.NewColumnPolicyFailClosed,
			},
			MaskingSalt: "unit-test-salt",
		})
		require.NoError(t, err)
		require.NotNil(t, report)
		assert.False(t, report.OK)

		for _, chk := range report.Checks {
			assert.NotContains(t, chk.Detail, "supersecret")
			assert.NotContains(t, chk.Detail, "othersecret")
		}
	})

	t.Run("redactConnErr hides password parameter", func(t *testing.T) {
		assert.Equal(t, "", redactConnErr(nil))
		assert.Equal(t, "dial failed: password=***", redactConnErr(errors.New("dial failed: password=topsecret host=db")))
	})
}
