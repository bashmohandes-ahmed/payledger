// Package openapi carries PayLedger's OpenAPI 3.1 specification
// (Day 12) and the small amount of machinery that keeps it honest:
//
//   - the spec is embedded in the binary, so GET /openapi.yaml
//     serves exactly the contract this build implements, never a
//     file that drifted on disk;
//   - Operations parses the spec's paths/methods/summaries/status
//     codes with a deliberately small line parser (the module is
//     dependency-free; a full YAML parser for three fields would
//     be the tail wagging the dog). The parser understands the
//     exact shape api/openapi.yaml is written in, and the tests
//     pin that shape: if the spec is reformatted beyond what the
//     parser reads, the contract tests fail loudly instead of
//     silently generating empty docs;
//   - RenderReferenceMarkdown / RenderReferenceHTML generate the
//     human reference from the same parse, so docs cannot list a
//     route the spec does not declare, and the committed
//     docs/api-reference.md is checked byte-for-byte against the
//     generator in tests.
//
// The canonical published copy is api/openapi.yaml at the repo
// root (where SDK generators and reviewers look); the embedded
// copy beside this file must stay byte-identical, enforced by
// TestEmbeddedSpecMatchesCanonicalCopy.
package openapi

import (
	_ "embed"
	"fmt"
	"html"
	"regexp"
	"sort"
	"strings"
)

//go:embed openapi.yaml
var spec []byte

// Spec returns the embedded OpenAPI document, byte for byte.
func Spec() []byte {
	out := make([]byte, len(spec))
	copy(out, spec)
	return out
}

// Operation is one path+method pair declared in the spec.
type Operation struct {
	Method      string // upper-case, e.g. POST
	Path        string // e.g. /v1/holds/{id}/capture
	OperationID string
	Summary     string
	Statuses    []string // declared response status codes, sorted
}

var (
	pathLine      = regexp.MustCompile(`^  (/\S*):$`)
	methodLine    = regexp.MustCompile(`^    (get|post|put|patch|delete):$`)
	summaryLine   = regexp.MustCompile(`^      summary: (.+)$`)
	operationLine = regexp.MustCompile(`^      operationId: (\S+)$`)
	responsesLine = regexp.MustCompile(`^      responses:$`)
	statusLine    = regexp.MustCompile(`^        '([0-9]{3})':$`)
	schemaLine    = regexp.MustCompile(`^    ([A-Za-z][A-Za-z0-9]*):$`)
	refLine       = regexp.MustCompile(`\$ref: '#/components/(schemas|responses|parameters)/([A-Za-z][A-Za-z0-9]*)'`)
)

// Operations parses the embedded spec. It errors on a spec shape
// it cannot read faithfully — an operation with no summary, no
// operationId or no declared responses is a spec bug, and
// generating partial docs from it would hide that bug.
func Operations() ([]Operation, error) {
	return parseOperations(string(spec))
}

func parseOperations(doc string) ([]Operation, error) {
	if strings.Contains(doc, "\t") {
		return nil, fmt.Errorf("openapi: spec contains tab indentation")
	}
	var ops []Operation
	var cur *Operation
	inPaths := false
	inResponses := false
	flush := func() error {
		if cur == nil {
			return nil
		}
		if cur.Summary == "" || cur.OperationID == "" {
			return fmt.Errorf("openapi: %s %s missing summary or operationId",
				cur.Method, cur.Path)
		}
		if len(cur.Statuses) == 0 {
			return fmt.Errorf("openapi: %s %s declares no responses",
				cur.Method, cur.Path)
		}
		sort.Strings(cur.Statuses)
		ops = append(ops, *cur)
		cur = nil
		return nil
	}
	path := ""
	for _, line := range strings.Split(doc, "\n") {
		switch {
		case line == "paths:":
			inPaths = true
			continue
		case inPaths && len(line) > 0 && line[0] != ' ':
			// A new top-level key (components:) ends paths.
			if err := flush(); err != nil {
				return nil, err
			}
			inPaths = false
			continue
		case !inPaths:
			continue
		}
		if m := pathLine.FindStringSubmatch(line); m != nil {
			if err := flush(); err != nil {
				return nil, err
			}
			path = m[1]
			inResponses = false
			continue
		}
		if m := methodLine.FindStringSubmatch(line); m != nil {
			if err := flush(); err != nil {
				return nil, err
			}
			if path == "" {
				return nil, fmt.Errorf("openapi: method %s outside any path", m[1])
			}
			cur = &Operation{Method: strings.ToUpper(m[1]), Path: path}
			inResponses = false
			continue
		}
		if cur == nil {
			continue
		}
		if m := summaryLine.FindStringSubmatch(line); m != nil {
			cur.Summary = strings.TrimSpace(m[1])
		}
		if m := operationLine.FindStringSubmatch(line); m != nil {
			cur.OperationID = m[1]
		}
		if responsesLine.MatchString(line) {
			inResponses = true
			continue
		}
		if inResponses {
			if m := statusLine.FindStringSubmatch(line); m != nil {
				cur.Statuses = append(cur.Statuses, m[1])
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if len(ops) == 0 {
		return nil, fmt.Errorf("openapi: no operations parsed from spec")
	}
	seen := map[string]bool{}
	for _, op := range ops {
		if seen[op.OperationID] {
			return nil, fmt.Errorf("openapi: duplicate operationId %q", op.OperationID)
		}
		seen[op.OperationID] = true
	}
	return ops, nil
}

// ValidateRefs checks every local $ref in the spec resolves to a
// component that exists. A dangling ref breaks SDK generation
// downstream; catching it here keeps the published spec usable.
func ValidateRefs() error {
	return validateRefs(string(spec))
}

func validateRefs(doc string) error {
	defined := map[string]map[string]bool{
		"schemas": {}, "responses": {}, "parameters": {},
	}
	section := ""
	for _, line := range strings.Split(doc, "\n") {
		switch line {
		case "  schemas:":
			section = "schemas"
			continue
		case "  responses:":
			section = "responses"
			continue
		case "  parameters:":
			section = "parameters"
			continue
		}
		if len(line) > 0 && line[0] != ' ' {
			section = ""
			continue
		}
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") {
			// Another components subsection (securitySchemes:).
			if line != "  schemas:" && line != "  responses:" &&
				line != "  parameters:" {
				section = ""
			}
			continue
		}
		if section != "" {
			if m := schemaLine.FindStringSubmatch(line); m != nil {
				defined[section][m[1]] = true
			}
		}
	}
	for _, m := range refLine.FindAllStringSubmatch(doc, -1) {
		if !defined[m[1]][m[2]] {
			return fmt.Errorf("openapi: unresolved $ref #/components/%s/%s",
				m[1], m[2])
		}
	}
	return nil
}

// RenderReferenceMarkdown generates docs/api-reference.md from
// the spec. Deterministic output: the committed file is compared
// byte-for-byte in tests, so regenerating is a deliberate act
// (go run ./cmd/payledger-apidocs), never a surprise diff.
func RenderReferenceMarkdown() (string, error) {
	ops, err := Operations()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("# PayLedger API reference\n\n")
	b.WriteString("Generated from [`api/openapi.yaml`](../api/openapi.yaml) " +
		"by `go run ./cmd/payledger-apidocs` — do not edit by hand. " +
		"The spec is the contract; contract tests drive every " +
		"operation below against the real handlers.\n\n")
	b.WriteString("Amounts are integer minor units, never floats. " +
		"Mutating payment calls are idempotent per `idempotency_key`. " +
		"Errors are `{\"error\":{\"code\":…,\"message\":…,\"request_id\":…}}`; " +
		"branch on `code`. All routes except `GET /healthz` require " +
		"an API key (`Authorization: Bearer <key>` or `X-API-Key`).\n\n")
	b.WriteString("| Method | Path | Operation | Summary | Responses |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, op := range ops {
		fmt.Fprintf(&b, "| %s | `%s` | `%s` | %s | %s |\n",
			op.Method, op.Path, op.OperationID, op.Summary,
			strings.Join(op.Statuses, ", "))
	}
	b.WriteString("\nFees, FX conversion and limits/fraud checks are Go " +
		"APIs today (Days 9–11) with no HTTP endpoints yet; they are " +
		"absent from this reference rather than documented as shipped. " +
		"See [docs/fees.md](fees.md), [docs/fx.md](fx.md) and " +
		"[docs/limits.md](limits.md).\n")
	return b.String(), nil
}

// RenderReferenceHTML renders the same reference as the /docs
// page: server-side, no JavaScript, no external assets, warm
// dark palette. Everything from the spec is HTML-escaped — the
// spec is ours, but a docs page that injects its input is a bug
// waiting for a less trusted spec.
func RenderReferenceHTML() (string, error) {
	ops, err := Operations()
	if err != nil {
		return "", err
	}
	var rows strings.Builder
	for _, op := range ops {
		fmt.Fprintf(&rows,
			"<tr><td class=\"m\">%s</td><td><code>%s</code></td>"+
				"<td>%s</td><td>%s</td></tr>\n",
			html.EscapeString(op.Method),
			html.EscapeString(op.Path),
			html.EscapeString(op.Summary),
			html.EscapeString(strings.Join(op.Statuses, ", ")))
	}
	return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>PayLedger API reference</title>
<style>
  :root{--bg:#171310;--panel:#221c16;--ink:#f0e4d3;
    --muted:#b8a68e;--line:#3d3226;--accent:#e8a33d}
  *{box-sizing:border-box}
  body{margin:0;background:var(--bg);color:var(--ink);
    font:15px/1.55 system-ui,-apple-system,"Segoe UI",sans-serif}
  main{max-width:980px;margin:0 auto;padding:28px 20px 40px}
  h1{font-size:24px;margin:0 0 6px}
  h1 .dot{color:var(--accent)}
  p{color:var(--muted)}
  code{color:var(--accent);font-size:13px}
  .panel{background:var(--panel);border:1px solid var(--line);
    border-radius:12px;padding:8px 16px;overflow-x:auto}
  table{width:100%;border-collapse:collapse;font-size:14px}
  th,td{text-align:left;padding:8px 10px;
    border-bottom:1px solid var(--line);vertical-align:top}
  th{color:var(--muted);font-size:12px;text-transform:uppercase;
    letter-spacing:.07em}
  td.m{font-weight:700;color:var(--accent);white-space:nowrap}
  a{color:var(--accent)}
</style>
</head>
<body>
<main>
<h1>PayLedger<span class="dot">.</span> API reference</h1>
<p>Generated from the OpenAPI spec this server was built with
(<a href="/openapi.yaml">/openapi.yaml</a>). Amounts are integer
minor units, never floats. Mutating payment calls are idempotent
per <code>idempotency_key</code>. Errors carry a stable
<code>error.code</code> — branch on the code, not the message.
Every route except <code>GET /healthz</code> requires an API key.</p>
<div class="panel">
<table>
<thead><tr><th>Method</th><th>Path</th><th>Summary</th>
<th>Responses</th></tr></thead>
<tbody>
` + rows.String() + `</tbody>
</table>
</div>
<p>Fees, FX conversion and limits/fraud checks are Go APIs today
with no HTTP endpoints yet, so they are absent here rather than
documented as shipped.</p>
</main>
</body>
</html>
`, nil
}
