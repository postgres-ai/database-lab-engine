//go:build ee
// +build ee

/*
2019 © Postgres.ai
*/

// Package features provides Enterprise features and their mocks.
package features

import (
	"gitlab.com/postgres-ai/database-lab/v3/joe/features/edition/ee/command/builder"
	"gitlab.com/postgres-ai/database-lab/v3/joe/features/edition/ee/entertainer"
	"gitlab.com/postgres-ai/database-lab/v3/joe/features/edition/ee/options"
)

// nolint:gochecknoinits
func init() {
	commandBuilder = builder.NewBuilder
	optionProvider = &options.Provider{}
	entertainerService = entertainer.New()
}
