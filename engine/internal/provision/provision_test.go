/*
2026 © Postgres.ai
*/

package provision

import (
	stderrors "errors"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
)

func TestIsCloneIntact(t *testing.T) {
	cause := stderrors.New("pool manager not found: pool1")

	testCases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "an intact marker", err: NewCloneIntactError(cause), want: true},
		{name: "an intact marker wrapped by pkg/errors", err: errors.Wrap(NewCloneIntactError(cause), "failed to reset"), want: true},
		{name: "an ordinary error", err: errors.Wrap(cause, "failed to destroy clone"), want: false},
		{name: "no error", err: nil, want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsCloneIntact(tc.err))
		})
	}
}
