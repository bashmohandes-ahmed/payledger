// Command payledger-import-journal imports a Day 2 journal file into
// Postgres, preserving transaction IDs and timestamps. The import is
// idempotent (accounts and idempotency keys), so it can be re-run
// safely after a partial failure.
//
// Usage:
//
//	payledger-import-journal -dry-run [-journal ./payledger.journal]
//	PAYLEDGER_DATABASE_URL=postgres://... payledger-import-journal [-journal path]
//
// Always dry-run first: it validates the whole journal (accounts,
// currencies, balance, duplicate keys) and reports counts without
// touching the database. The real import needs a driver compiled in
// (see docs/postgres.md): go build -tags pgxdriver ./...
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/pgstore"
	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

func main() {
	journalPath := flag.String("journal", "./payledger.journal", "path to the journal file to import")
	dryRun := flag.Bool("dry-run", false, "validate and count only; write nothing")
	driver := flag.String("driver", "pgx", "database/sql driver name")
	flag.Parse()

	journal, err := store.Open(*journalPath)
	if err != nil {
		log.Fatalf("payledger-import-journal: %v", err)
	}
	defer journal.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	var target pgstore.ImportTarget
	if !*dryRun {
		db, err := pgstore.OpenDB(*driver, os.Getenv("PAYLEDGER_DATABASE_URL"))
		if err != nil {
			log.Fatalf("payledger-import-journal: %v", err)
		}
		defer db.Close()
		pg := pgstore.New(db)
		if err := pg.CheckMigrated(ctx); err != nil {
			log.Fatalf("payledger-import-journal: %v", err)
		}
		target = pg
	}

	rep, err := pgstore.ImportJournal(ctx, journal, target, pgstore.ImportOptions{DryRun: *dryRun})
	printReport(rep)
	if err != nil {
		log.Fatalf("payledger-import-journal: %v", err)
	}
	if rep.TruncatedTail {
		fmt.Println("warning: journal ended in a torn/corrupt record; " +
			"the valid (acknowledged) prefix was imported and the tail discarded")
	}
}

func printReport(rep pgstore.ImportReport) {
	mode := "import"
	if rep.DryRun {
		mode = "dry run (nothing written)"
	}
	fmt.Printf("%s: %d records, %d accounts planned (%d created, %d existing), "+
		"%d transactions seen (%d added, %d duplicates), "+
		"%d holds planned (%d added, %d duplicates, %d settlements), "+
		"%d reversals planned (%d added, %d duplicates)\n",
		mode, rep.Records, rep.AccountsPlanned, rep.AccountsCreated, rep.AccountsExisting,
		rep.TransactionsSeen, rep.TransactionsAdded, rep.TransactionsDup,
		rep.HoldsPlanned, rep.HoldsAdded, rep.HoldsDup, rep.HoldSettlements,
		rep.ReversalsPlanned, rep.ReversalsAdded, rep.ReversalsDup)
}
