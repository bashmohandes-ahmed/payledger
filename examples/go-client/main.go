// Command go-client is a runnable example of the PayLedger Go SDK:
// open two accounts, transfer with an idempotency key (safe to
// re-run the transfer line — the server reports duplicate=true
// instead of moving money twice), then read the balance.
//
//	PAYLEDGER_URL=http://localhost:8080 PAYLEDGER_API_KEY=... \
//	  go run ./examples/go-client
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/bashmohandes-ahmed/payledger/sdk/payledger"
)

func main() {
	url := os.Getenv("PAYLEDGER_URL")
	if url == "" {
		url = "http://localhost:8080"
	}
	client := payledger.New(url,
		payledger.WithAPIKey(os.Getenv("PAYLEDGER_API_KEY")))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := client.Health(ctx); err != nil {
		log.Fatalf("health: %v", err)
	}
	for _, id := range []string{"alice", "bob"} {
		if _, err := client.OpenAccount(ctx, id, "EUR"); err != nil &&
			!payledger.IsCode(err, "account_exists") {
			log.Fatalf("open %s: %v", id, err)
		}
	}
	// One key per logical payment. Retries inside the SDK reuse it;
	// if this program is re-run with the same key, the transfer is
	// acknowledged as a duplicate, not applied twice.
	tx, err := client.Transfer(ctx, "example-payment-1", "EUR",
		"alice", "bob", 1250)
	if err != nil {
		log.Fatalf("transfer: %v", err)
	}
	fmt.Printf("transaction %s duplicate=%v\n", tx.ID, tx.Duplicate)
	balance, err := client.Balance(ctx, "bob")
	if err != nil {
		log.Fatalf("balance: %v", err)
	}
	fmt.Printf("bob: posted=%d held=%d available=%d %s (minor units)\n",
		balance.PostedMinor, balance.HeldMinor,
		balance.AvailableMinor, balance.Currency)
}
