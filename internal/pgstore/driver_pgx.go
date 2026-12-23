//go:build pgxdriver

package pgstore

// Registers pgx's database/sql adapter under the driver name "pgx".
//
// This file is behind the pgxdriver build tag so the default build —
// and the whole unit-test suite — needs no third-party dependencies
// and no network. To build binaries that can actually talk to
// Postgres:
//
//	go get github.com/jackc/pgx/v5
//	go build -tags pgxdriver ./...
//
// The blank import is the entire integration: pgstore speaks
// database/sql, so swapping drivers never touches ledger code.
import _ "github.com/jackc/pgx/v5/stdlib"
