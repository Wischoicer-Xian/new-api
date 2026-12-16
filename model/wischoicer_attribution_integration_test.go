//go:build integration

// Compiled ONLY with `go test -tags integration ./...`. It reruns the managed
// owner confirmation matrix on the production database engine: the lookup is a
// point read on wischoicer_identities.user_id (unique index), and "no row" must
// read as unconfirmed on MySQL and PostgreSQL exactly as it does on SQLite.
// See model/wischoicer_attribution_test.go for the case table.
package model

import "testing"

func TestResolveWischoicerAttribution_OwnerMatrixOnRowLockDB(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	runWischoicerAttributionOwnerMatrix(t)
}
