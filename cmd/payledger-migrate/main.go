// Command payledger-migrate applies (or rolls back) PayLedger's
// embedded Postgres migrations. Schema changes are an explicit
// operator action, separate from starting the server.
//
// Usage:
//
//	PAYLEDGER_DATABASE_URL=postgres://... payledger-migrate [-status]
//	PAYLEDGER_DATABASE_URL=postgres://... payledger-migrate -down-to 0
//	payledger-migrate -list        # embedded migrations, no database needed
//
// The binary needs a Postgres driver compiled in (see
// docs/postgres.md): go build -tags pgxdriver ./cmd/payledger-migrate
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/pgstore"
)

func main() {
	list := flag.Bool("list", false, "list embedded migrations and exit (no database needed)")
	status := flag.Bool("status", false, "show applied/pending migrations and exit")
	downTo := flag.Int("down-to", -1, "roll back migrations above this version (0 = all); destructive")
	driver := flag.String("driver", "pgx", "database/sql driver name")
	flag.Parse()

	if *list {
		migrations, err := pgstore.Migrations()
		if err != nil {
			log.Fatalf("payledger-migrate: %v", err)
		}
		for _, m := range migrations {
			fmt.Printf("%04d_%s  sha256:%s\n", m.Version, m.Name, m.Checksum[:12])
		}
		return
	}

	db, err := pgstore.OpenDB(*driver, os.Getenv("PAYLEDGER_DATABASE_URL"))
	if err != nil {
		log.Fatalf("payledger-migrate: %v", err)
	}
	defer db.Close()
	store := pgstore.New(db)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	switch {
	case *status:
		applied, pending, err := store.MigrationStatus(ctx)
		if err != nil {
			log.Fatalf("payledger-migrate: %v", err)
		}
		for _, a := range applied {
			fmt.Printf("applied  %04d_%s\n", a.Version, a.Name)
		}
		for _, m := range pending {
			fmt.Printf("pending  %04d_%s\n", m.Version, m.Name)
		}
		if len(pending) == 0 {
			fmt.Println("schema is up to date")
		}
	case *downTo >= 0:
		// Down migrations drop tables. Say so plainly, every time.
		fmt.Fprintf(os.Stderr, "rolling back migrations above version %d: this drops ledger tables\n", *downTo)
		done, err := store.MigrateDown(ctx, *downTo)
		if err != nil {
			log.Fatalf("payledger-migrate: %v (rolled back so far: %v)", err, done)
		}
		fmt.Printf("rolled back versions %v\n", done)
	default:
		done, err := store.Migrate(ctx)
		if err != nil {
			log.Fatalf("payledger-migrate: %v (applied so far: %v)", err, done)
		}
		if len(done) == 0 {
			fmt.Println("schema already up to date")
		} else {
			fmt.Printf("applied migrations %v\n", done)
		}
	}
}
