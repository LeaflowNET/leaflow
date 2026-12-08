package leaflow

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/LeaflowNET/leaflow/pkg/spec"
	"github.com/LeaflowNET/leaflow/pkg/validate"
)

func TestRequestRoutesHeaderAndQueryParameters(t *testing.T) {
	operation := &Operation{
		spec: &spec.Operation{
			ID:      "create-resource",
			Service: "example",
			Method:  http.MethodPost,
			Path:    "/resources",
		},
		bodyKey: "body",
		inputs: &spec.Inputs{Body: openapi3.NewObjectSchema(), Query: []*openapi3.Parameter{
			{
				Name:   "Idempotency-Key",
				In:     openapi3.ParameterInHeader,
				Schema: openapi3.NewSchemaRef("", openapi3.NewStringSchema()),
			},
			{
				Name:   "region",
				In:     openapi3.ParameterInQuery,
				Schema: openapi3.NewSchemaRef("", openapi3.NewStringSchema()),
			},
		}},
	}

	request, err := operation.Request(map[string]any{
		"Idempotency-Key": "synthetic-key",
		"region":          "test-region",
		"body":            map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := request.Header.Get("Idempotency-Key"); got != "synthetic-key" {
		t.Fatalf("header = %q, want %q", got, "synthetic-key")
	}
	if request.Query.Has("Idempotency-Key") {
		t.Fatal("header parameter was added to the query")
	}
	if got := request.Query.Get("region"); got != "test-region" {
		t.Fatalf("query region = %q, want %q", got, "test-region")
	}
	if request.Header.Get("region") != "" {
		t.Fatal("query parameter was added to the headers")
	}
}

func TestSchemaDescribesParameterLocation(t *testing.T) {
	operation := &Operation{
		spec: &spec.Operation{ID: "create-resource", Service: "example"},
		inputs: &spec.Inputs{Query: []*openapi3.Parameter{
			{
				Name:   "Idempotency-Key",
				In:     openapi3.ParameterInHeader,
				Schema: openapi3.NewSchemaRef("", openapi3.NewStringSchema()),
			},
		}},
	}

	schema := operation.Schema()
	properties := schema["properties"].(map[string]any)
	header := properties["Idempotency-Key"].(map[string]any)
	if got := header["description"]; got != "header parameter" {
		t.Fatalf("header description = %q, want %q", got, "header parameter")
	}
}

// Aggregating several field failures must keep their diagnostics: the returned
// error stays free of values, but a caller logging Diagnostic still sees them.
func TestRequestKeepsValidationDetails(t *testing.T) {
	operation := &Operation{
		spec:    &spec.Operation{ID: "create-resource", Service: "example", Method: http.MethodPost, Path: "/resources"},
		bodyKey: "body",
		inputs: &spec.Inputs{
			Body: openapi3.NewObjectSchema().WithProperty("data", openapi3.NewStringSchema()),
		},
	}

	_, err := operation.Request(map[string]any{
		"body": map[string]any{"data": map[string]string{"client_secret": "SENTINEL"}},
	})
	if err == nil {
		t.Fatal("expected validation to fail")
	}

	if strings.Contains(err.Error(), "SENTINEL") {
		t.Fatalf("the error echoed the value: %v", err)
	}

	var validationErr *validate.Error
	if !errors.As(err, &validationErr) {
		t.Fatalf("expected a validation error, got %T", err)
	}

	if !strings.Contains(validationErr.Diagnostic(), "SENTINEL") {
		t.Fatalf("the aggregated diagnostic lost the value: %s", validationErr.Diagnostic())
	}
}

func TestReadOnlyIncludesQueryOperations(t *testing.T) {
	client, err := New(Options{
		Services: []string{"billing"},
		ReadOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{
		"search-prices",
		"query-quotes",
		"preview-batch-invoice-payment",
		"query-usage-breakdowns",
		"estimate-usage",
		"preview-order-refund",
		"preview-withdrawal",
	} {
		op, err := client.Operation("billing", id)
		if err != nil {
			t.Fatalf("read-only client dropped QUERY operation billing/%s: %v", id, err)
		}
		if !op.ReadOnly() {
			t.Errorf("billing/%s.ReadOnly() = false, want true", id)
		}
	}

	if _, err := client.Operation("billing", "confirm-checkout-session"); err == nil {
		t.Fatal("read-only client exposed write operation billing/confirm-checkout-session")
	}
}
