package openapi

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The embedded spec and the canonical api/openapi.yaml must never
// drift: reviewers and SDK generators read the repo-root copy,
// the server serves the embedded one.
func TestEmbeddedSpecMatchesCanonicalCopy(t *testing.T) {
	canonical, err := os.ReadFile(filepath.Join("..", "..", "api", "openapi.yaml"))
	if err != nil {
		t.Fatalf("read canonical spec: %v", err)
	}
	if !bytes.Equal(canonical, Spec()) {
		t.Fatal("api/openapi.yaml and internal/openapi/openapi.yaml differ; " +
			"edit one and copy it over the other")
	}
}

func TestSpecDeclaresOpenAPI31AndSecurity(t *testing.T) {
	doc := string(Spec())
	for _, want := range []string{
		"openapi: 3.1.0",
		"title: PayLedger API",
		"bearerAuth:",
		"scheme: bearer",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("spec missing %q", want)
		}
	}
	if strings.Contains(doc, "\t") {
		t.Error("spec contains tab indentation")
	}
}

func TestOperationsParseCompletely(t *testing.T) {
	ops, err := Operations()
	if err != nil {
		t.Fatalf("Operations: %v", err)
	}
	if len(ops) != 13 {
		t.Fatalf("parsed %d operations, want 13: %+v", len(ops), ops)
	}
	byID := map[string]Operation{}
	for _, op := range ops {
		byID[op.OperationID] = op
		if op.Summary == "" || len(op.Statuses) == 0 {
			t.Errorf("incomplete operation: %+v", op)
		}
	}
	// Spot-check the money-moving routes and their success codes.
	for id, want := range map[string]struct{ method, path, ok string }{
		"postTransaction": {"POST", "/v1/transactions", "201"},
		"reserveHold":     {"POST", "/v1/holds", "201"},
		"captureHold":     {"POST", "/v1/holds/{id}/capture", "201"},
		"releaseHold":     {"POST", "/v1/holds/{id}/release", "200"},
		"createReversal":  {"POST", "/v1/transactions/{id}/reversals", "201"},
		"getBalance":      {"GET", "/v1/accounts/{id}/balance", "200"},
		"getHealth":       {"GET", "/healthz", "200"},
	} {
		op, ok := byID[id]
		if !ok {
			t.Errorf("missing operation %s", id)
			continue
		}
		if op.Method != want.method || op.Path != want.path {
			t.Errorf("%s = %s %s, want %s %s",
				id, op.Method, op.Path, want.method, want.path)
		}
		found := false
		for _, s := range op.Statuses {
			if s == want.ok {
				found = true
			}
		}
		if !found {
			t.Errorf("%s statuses %v missing success %s",
				id, op.Statuses, want.ok)
		}
	}
}

func TestValidateRefsResolvesEveryRef(t *testing.T) {
	if err := ValidateRefs(); err != nil {
		t.Fatalf("ValidateRefs: %v", err)
	}
	// A dangling ref must be caught, not shipped to SDK generators.
	broken := strings.Replace(string(Spec()),
		"#/components/schemas/Hold'", "#/components/schemas/Nope'", 1)
	if err := validateRefs(broken); err == nil {
		t.Fatal("validateRefs accepted a dangling $ref")
	}
}

func TestParserRejectsIncompleteSpec(t *testing.T) {
	for name, doc := range map[string]string{
		"no summary": "paths:\n  /x:\n    get:\n" +
			"      operationId: getX\n      responses:\n" +
			"        '200':\n          description: ok\n",
		"no responses": "paths:\n  /x:\n    get:\n" +
			"      summary: X\n      operationId: getX\n",
		"duplicate id": "paths:\n  /x:\n    get:\n" +
			"      summary: X\n      operationId: same\n" +
			"      responses:\n        '200':\n" +
			"          description: ok\n" +
			"  /y:\n    get:\n" +
			"      summary: Y\n      operationId: same\n" +
			"      responses:\n        '200':\n" +
			"          description: ok\n",
		"tabs":  "paths:\n\t/x:\n",
		"empty": "openapi: 3.1.0\n",
	} {
		if _, err := parseOperations(doc); err == nil {
			t.Errorf("%s: parser accepted an incomplete spec", name)
		}
	}
}

// The committed reference must equal the generator output byte
// for byte, so docs change only when the spec changes.
func TestCommittedReferenceMatchesGenerator(t *testing.T) {
	generated, err := RenderReferenceMarkdown()
	if err != nil {
		t.Fatalf("RenderReferenceMarkdown: %v", err)
	}
	committed, err := os.ReadFile(
		filepath.Join("..", "..", "docs", "api-reference.md"))
	if err != nil {
		t.Fatalf("read committed reference: %v", err)
	}
	if string(committed) != generated {
		t.Fatal("docs/api-reference.md is stale; " +
			"run go run ./cmd/payledger-apidocs")
	}
	ops, _ := Operations()
	for _, op := range ops {
		if !strings.Contains(generated, op.Path) {
			t.Errorf("reference missing %s %s", op.Method, op.Path)
		}
	}
}

func TestReferenceHTMLIsSelfContainedAndDark(t *testing.T) {
	page, err := RenderReferenceHTML()
	if err != nil {
		t.Fatalf("RenderReferenceHTML: %v", err)
	}
	for _, want := range []string{
		"PayLedger", "/v1/transactions", "/openapi.yaml",
		"--bg:#171310",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("docs page missing %q", want)
		}
	}
	// No scripts, no external assets, no blue/white backgrounds.
	for _, banned := range []string{
		"<script", "http://", "https://",
		"background:#fff", "background: #fff",
		"background:white", "background: white",
		"background:blue", "background: blue",
	} {
		if strings.Contains(strings.ToLower(page), banned) {
			t.Errorf("docs page contains banned %q", banned)
		}
	}
}
