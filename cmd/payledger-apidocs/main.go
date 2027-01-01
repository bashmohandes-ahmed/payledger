// Command payledger-apidocs regenerates docs/api-reference.md
// from the embedded OpenAPI spec (Day 12).
//
// Usage (from the repo root):
//
//	go run ./cmd/payledger-apidocs            # write docs/api-reference.md
//	go run ./cmd/payledger-apidocs -stdout    # print instead
//	go run ./cmd/payledger-apidocs -check     # fail if committed doc is stale
//
// The reference is generated, never hand-edited: the spec is the
// contract, and a test compares the committed file byte-for-byte
// with this generator's output.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bashmohandes-ahmed/payledger/internal/openapi"
)

func main() {
	stdout := flag.Bool("stdout", false, "print the reference instead of writing it")
	check := flag.Bool("check", false, "exit non-zero if docs/api-reference.md is stale")
	out := flag.String("out", filepath.Join("docs", "api-reference.md"),
		"output path (relative to the working directory)")
	flag.Parse()

	doc, err := openapi.RenderReferenceMarkdown()
	if err != nil {
		fmt.Fprintln(os.Stderr, "payledger-apidocs:", err)
		os.Exit(1)
	}
	switch {
	case *stdout:
		fmt.Print(doc)
	case *check:
		current, err := os.ReadFile(*out)
		if err != nil {
			fmt.Fprintln(os.Stderr, "payledger-apidocs:", err)
			os.Exit(1)
		}
		if string(current) != doc {
			fmt.Fprintf(os.Stderr,
				"payledger-apidocs: %s is stale; run go run ./cmd/payledger-apidocs\n",
				*out)
			os.Exit(1)
		}
		fmt.Println(*out, "is up to date")
	default:
		if err := os.WriteFile(*out, []byte(doc), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "payledger-apidocs:", err)
			os.Exit(1)
		}
		fmt.Println("wrote", *out)
	}
}
