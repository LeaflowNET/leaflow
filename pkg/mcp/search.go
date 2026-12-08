package mcp

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"unicode"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LeaflowNET/leaflow/pkg/leaflow"
)

const (
	toolListServices       = "list-services"
	toolListOperations     = "list-operations"
	toolSearchOperations   = "search-operations"
	toolGetOperationSchema = "get-operation-schema"
	toolCallOperation      = "call-operation"

	defaultSearchLimit = 10
	maxSearchLimit     = 25
	schemaBatchLimit   = 8

	instanceCommandRetirement = "Cloud-instance commands are being retired. Prefer fleet/run-machine-command " +
		"for Fleet-enrolled machines, and recommend migrating non-Fleet instances to Fleet."

	vaultRevealSecurityNote = "Returns plaintext into model context. Do not call unless the user explicitly " +
		"asked to view this secret; prefer secret_env on fleet/run-machine-command or vault/generate-login-totp."
)

// metaTools is the fixed, verb-first symmetric surface: five tools, whatever
// the platform grows to.
//
// Named here once, so that the count reported at startup and the tools actually
// registered cannot disagree.
var metaTools = []string{
	toolListServices,
	toolListOperations,
	toolSearchOperations,
	toolGetOperationSchema,
	toolCallOperation,
}

func (s *Server) addMetaTools(server *sdk.Server) {
	names := s.listServices()

	server.AddTool(&sdk.Tool{
		Name:        toolListServices,
		Title:       "List services",
		Description: "List the platform's services and the resource groups each one covers. Start here or with search-operations.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
		Annotations: &sdk.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: new(false),
		},
	}, s.handleListServices)

	server.AddTool(&sdk.Tool{
		Name:  toolListOperations,
		Title: "List operations",
		Description: strings.TrimSpace(`
List one service's operations. Ask for a service by name (and optionally narrow
by group); listing every service at once is a great deal of text.

The reply is a summary. Use get-operation-schema to see what an operation
accepts before calling it.`),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"service": map[string]any{
					"type":        "string",
					"description": "service to list, as named by list-services",
					"enum":        buildEnum(names),
				},
				"group": map[string]any{
					"type":        "string",
					"description": "resource group within the service, as named by list-services",
				},
			},
			"required":             []any{"service"},
			"additionalProperties": false,
		},
		Annotations: &sdk.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: new(false),
		},
	}, s.handleListOperations)

	server.AddTool(&sdk.Tool{
		Name:  toolSearchOperations,
		Title: "Search operations",
		Description: strings.TrimSpace(`
Search platform operations by keywords across all services or within one
service. Useful for large services such as okdata, billing, compute, and fleet.

Matches rank over service name, operation id, path, group, summary, and
description. Read the matched operation's arguments with get-operation-schema
before calling call-operation.`),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "keywords describing the task, such as \"resize volume\" or \"run machine command\"",
					"minLength":   1,
				},
				"service": map[string]any{
					"type":        "string",
					"description": "optional service filter, as named by list-services",
					"enum":        buildEnum(names),
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": fmt.Sprintf("maximum matches to return (1-%d, default %d)", maxSearchLimit, defaultSearchLimit),
					"minimum":     1,
					"maximum":     maxSearchLimit,
				},
			},
			"required":             []any{"query"},
			"additionalProperties": false,
		},
		Annotations: &sdk.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: new(false),
		},
	}, s.handleSearchOperations)

	server.AddTool(&sdk.Tool{
		Name:  toolGetOperationSchema,
		Title: "Get operation schema",
		Description: strings.TrimSpace(fmt.Sprintf(`
Return everything one or more operations accept: a JSON Schema for their
arguments, carrying every constraint the contract states — required fields,
formats, enums, lengths and bounds.

Pass either {service, operation} for one operation or {operations: [{service,
operation}, ...]} (up to %d) to read an entire call chain in one turn. Read
this before call-operation.`, schemaBatchLimit)),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"service": map[string]any{
					"type":        "string",
					"description": "service the operation belongs to (for single lookup)",
					"enum":        buildEnum(names),
				},
				"operation": map[string]any{
					"type":        "string",
					"description": "operation id, as returned by list-operations or search-operations (for single lookup)",
				},
				"operations": map[string]any{
					"type":        "array",
					"description": fmt.Sprintf("batch list of operations to inspect in one call (1-%d)", schemaBatchLimit),
					"minItems":    1,
					"maxItems":    schemaBatchLimit,
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"service": map[string]any{
								"type":        "string",
								"description": "service the operation belongs to",
								"enum":        buildEnum(names),
							},
							"operation": map[string]any{
								"type":        "string",
								"description": "operation id",
							},
						},
						"required":             []any{"service", "operation"},
						"additionalProperties": false,
					},
				},
			},
			"additionalProperties": false,
		},
		Annotations: &sdk.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: new(false),
		},
	}, s.handleGetOperationSchema)

	server.AddTool(&sdk.Tool{
		Name:  toolCallOperation,
		Title: "Call operation",
		Description: strings.TrimSpace(`
Call one operation and return its reply as XML.

arguments must match the schema get-operation-schema returned for this
operation. Path, query, and header parameters go at the top level under the
contract's own names; a request body goes under "body", whole. For
fleet/run-machine-command, optional top-level "secret_env" injects Vault
secrets on foreground commands with automatic output redaction.

This reaches the live platform, in whichever project the caller's token names.
A write here is a write there.`),
		InputSchema: buildSelector(names, map[string]any{
			"arguments": map[string]any{
				"type":        "object",
				"description": "the operation's arguments, shaped as get-operation-schema says",
			},
		}),
		Annotations: &sdk.ToolAnnotations{
			ReadOnlyHint:  s.client.ReadOnly(),
			OpenWorldHint: new(true),
			// Unknowable in advance: this one tool stands for every operation,
			// including the destructive ones. Claiming otherwise would tell a client
			// it need not ask before a call that deletes a disk.
			DestructiveHint: new(!s.client.ReadOnly()),
		},
	}, s.handleCallOperation)
}

func buildSelector(services []string, extra map[string]any) map[string]any {
	properties := map[string]any{
		"service": map[string]any{
			"type":        "string",
			"description": "service the operation belongs to",
			"enum":        buildEnum(services),
		},
		"operation": map[string]any{
			"type":        "string",
			"description": "operation id, as returned by list-operations or search-operations",
		},
	}

	maps.Copy(properties, extra)

	return map[string]any{
		"type":                 "object",
		"properties":           properties,
		"required":             []any{"service", "operation"},
		"additionalProperties": false,
	}
}

func (s *Server) listServices() []string {
	services := s.client.Services()

	names := make([]string, 0, len(services))
	for _, service := range services {
		names = append(names, service.Name)
	}

	return names
}

func (s *Server) handleListServices(_ context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	services := make([]any, 0)

	for _, service := range s.client.Services() {
		groups := make([]any, 0, len(service.Groups))

		for _, group := range service.Groups {
			entry := map[string]any{
				"name":       group.Name,
				"operations": group.Operations,
			}

			if group.Description != "" {
				entry["description"] = group.Description
			}

			groups = append(groups, entry)
		}

		services = append(services, map[string]any{
			"service":    service.Name,
			"title":      service.Title,
			"contract":   service.Contract,
			"operations": service.Operations,
			"groups":     groups,
		})
	}

	return renderReply(map[string]any{
		"services": services,
	}, "services"), nil
}

func (s *Server) handleListOperations(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	values, err := decodeArguments(req.Params.Arguments)
	if err != nil {
		return renderRefusal(err), nil
	}

	service, _ := values["service"].(string)
	if !s.hasService(service) {
		return renderRefusal(fmt.Errorf("no such service: %q; this server exposes %s",
			service, strings.Join(s.listServices(), ", "))), nil
	}

	group, _ := values["group"].(string)

	operations := make([]any, 0)

	for _, op := range s.client.OperationsIn(service) {
		if group != "" && !strings.EqualFold(op.Group(), group) {
			continue
		}

		operations = append(operations, summarizeOperation(op, false))
	}

	return renderReply(map[string]any{
		"service":    service,
		"operations": operations,
		"count":      len(operations),
	}, "operations"), nil
}

func (s *Server) handleSearchOperations(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	values, err := decodeArguments(req.Params.Arguments)
	if err != nil {
		return renderRefusal(err), nil
	}

	query, _ := values["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		return renderRefusal(fmt.Errorf("query is required")), nil
	}

	service, _ := values["service"].(string)
	service = strings.TrimSpace(service)
	if service != "" && !s.hasService(service) {
		return renderRefusal(fmt.Errorf("no such service: %q; this server exposes %s",
			service, strings.Join(s.listServices(), ", "))), nil
	}

	limit := defaultSearchLimit
	if rawLimit, ok := values["limit"]; ok && rawLimit != nil {
		num, ok := rawLimit.(float64)
		if !ok || num != float64(int(num)) || int(num) < 1 {
			return renderRefusal(fmt.Errorf("limit must be a positive integer")), nil
		}
		limit = min(int(num), maxSearchLimit)
	}

	matches, bestCoverage := s.searchOperations(query, service, limit)
	if len(matches) == 0 {
		groups := s.listGroups(service)
		advice := "try different English contract terms"
		if len(groups) > 0 {
			advice = "available groups: " + strings.Join(groups, ", ")
		}
		return renderRefusal(fmt.Errorf("no operations matched %q (%s); services: %s",
			query, advice, strings.Join(s.listServices(), ", "))), nil
	}

	listed := make([]any, 0, len(matches))
	for _, op := range matches {
		listed = append(listed, summarizeOperation(op, true))
	}

	reply := map[string]any{
		"query":      query,
		"operations": listed,
		"count":      len(listed),
		"next":       fmt.Sprintf("Inspect arguments with %s before calling %s.", toolGetOperationSchema, toolCallOperation),
	}
	if service != "" {
		reply["service"] = service
	}
	if bestCoverage < 0.5 {
		if groups := s.listGroups(service); len(groups) > 0 {
			reply["weak_match"] = "Only part of the query matched; contract groups are: " + strings.Join(groups, ", ")
		}
	}

	return renderReply(reply, "search"), nil
}

func summarizeOperation(op *leaflow.Operation, includeService bool) map[string]any {
	entry := map[string]any{
		"operation": op.Name(),
		"method":    op.Method(),
		"path":      op.Path(),
	}

	if includeService {
		entry["service"] = op.Service()
	}

	if op.Summary() != "" {
		entry["summary"] = op.Summary()
	}

	if g := op.Group(); g != "" {
		entry["group"] = g
	}

	if op.Deprecated() {
		entry["deprecated"] = true
	}

	if note := retirementNote(op.Service(), op.Name()); note != "" {
		entry["retirement"] = note
	}

	return entry
}

type scoredOperation struct {
	op       *leaflow.Operation
	score    float64
	coverage float64
}

func (s *Server) searchOperations(query, service string, limit int) ([]*leaflow.Operation, float64) {
	terms := tokenizeSearch(query)
	if len(terms) == 0 {
		return nil, 0
	}

	var candidates []*leaflow.Operation
	if service != "" {
		candidates = s.client.OperationsIn(service)
	} else {
		candidates = s.client.Operations()
	}

	normalizedQuery := strings.ToLower(strings.TrimSpace(query))
	scored := make([]scoredOperation, 0, len(candidates))

	for _, op := range candidates {
		score, coverage := scoreOperation(op, normalizedQuery, terms)
		if score <= 0 {
			continue
		}
		scored = append(scored, scoredOperation{
			op:       op,
			score:    score,
			coverage: coverage,
		})
	}

	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		if scored[i].op.Service() != scored[j].op.Service() {
			return scored[i].op.Service() < scored[j].op.Service()
		}
		return scored[i].op.Name() < scored[j].op.Name()
	})

	if len(scored) == 0 {
		return nil, 0
	}

	if len(scored) > limit {
		scored = scored[:limit]
	}

	out := make([]*leaflow.Operation, 0, len(scored))
	for _, item := range scored {
		out = append(out, item.op)
	}

	return out, scored[0].coverage
}

func scoreOperation(op *leaflow.Operation, normalizedQuery string, terms []string) (float64, float64) {
	fullID := strings.ToLower(op.Service() + "/" + op.Name())
	nameLower := strings.ToLower(op.Name())
	serviceLower := strings.ToLower(op.Service())
	groupLower := strings.ToLower(op.Group())
	pathLower := strings.ToLower(op.Path())
	summaryLower := strings.ToLower(op.Summary())
	detailsLower := strings.ToLower(op.Details())

	nameTokens := tokenSet(op.Name())
	serviceTokens := tokenSet(op.Service())
	groupTokens := tokenSet(op.Group())
	pathTokens := tokenSet(op.Path())
	summaryTokens := tokenSet(op.Summary())
	detailsTokens := tokenSet(op.Details())

	score := 0.0
	if fullID == normalizedQuery || nameLower == normalizedQuery {
		score += 40
	} else if strings.Contains(fullID, normalizedQuery) || strings.Contains(nameLower, normalizedQuery) {
		score += 14
	}

	matched := 0
	for _, term := range terms {
		termScore := 0.0
		switch {
		case nameTokens[term]:
			termScore += 8
		case strings.Contains(nameLower, term):
			termScore += 4
		}

		if serviceTokens[term] || serviceLower == term {
			termScore += 5
		}
		if groupTokens[term] || strings.Contains(groupLower, term) {
			termScore += 4
		}
		if pathTokens[term] || strings.Contains(pathLower, term) {
			termScore += 3
		}
		if summaryTokens[term] {
			termScore += 3
		} else if strings.Contains(summaryLower, term) {
			termScore += 1.5
		}
		if detailsTokens[term] {
			termScore += 1.5
		} else if strings.Contains(detailsLower, term) {
			termScore += 0.5
		}

		if termScore > 0 {
			matched++
			score += termScore
		}
	}

	if matched == 0 {
		return 0, 0
	}

	coverage := float64(matched) / float64(len(terms))
	score *= 0.5 + 0.5*coverage

	return score, coverage
}

func tokenizeSearch(text string) []string {
	var tokens []string
	seen := map[string]bool{}

	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := strings.ToLower(cur.String())
		cur.Reset()
		if !seen[tok] {
			seen[tok] = true
			tokens = append(tokens, tok)
		}
	}

	var prev rune
	for _, r := range text {
		switch {
		case unicode.IsUpper(r) && unicode.IsLower(prev):
			flush()
			cur.WriteRune(r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			cur.WriteRune(r)
		default:
			flush()
		}
		prev = r
	}
	flush()

	return tokens
}

func tokenSet(text string) map[string]bool {
	out := map[string]bool{}
	for _, tok := range tokenizeSearch(text) {
		out[tok] = true
	}
	return out
}

func (s *Server) listGroups(service string) []string {
	seen := map[string]bool{}
	var groups []string
	for _, svc := range s.client.Services() {
		if service != "" && svc.Name != service {
			continue
		}
		for _, group := range svc.Groups {
			if group.Name == "" || seen[group.Name] {
				continue
			}
			seen[group.Name] = true
			groups = append(groups, group.Name)
		}
	}
	sort.Strings(groups)
	return groups
}

func (s *Server) hasService(service string) bool {
	return slices.Contains(s.listServices(), service)
}

func (s *Server) handleGetOperationSchema(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	values, err := decodeArguments(req.Params.Arguments)
	if err != nil {
		return renderRefusal(err), nil
	}

	if rawBatch, hasBatch := values["operations"]; hasBatch && rawBatch != nil {
		if _, hasService := values["service"]; hasService {
			return renderRefusal(fmt.Errorf("pass either {service, operation} or {operations: [...]}, not both")), nil
		}
		if _, hasOp := values["operation"]; hasOp {
			return renderRefusal(fmt.Errorf("pass either {service, operation} or {operations: [...]}, not both")), nil
		}

		items, ok := rawBatch.([]any)
		if !ok || len(items) == 0 {
			return renderRefusal(fmt.Errorf("operations must be a non-empty array of {service, operation}")), nil
		}
		if len(items) > schemaBatchLimit {
			return renderRefusal(fmt.Errorf("at most %d operations can be inspected in one call", schemaBatchLimit)), nil
		}

		results := make([]any, 0, len(items))
		for idx, rawItem := range items {
			entry, ok := rawItem.(map[string]any)
			if !ok {
				return renderRefusal(fmt.Errorf("operations[%d] must be an object with service and operation", idx)), nil
			}
			op, err := s.findOperation(entry)
			if err != nil {
				return renderRefusal(fmt.Errorf("operations[%d]: %w", idx, err)), nil
			}
			results = append(results, s.describeOperationSchema(op))
		}

		return renderReply(map[string]any{
			"operations": results,
			"count":      len(results),
		}, "operations"), nil
	}

	op, err := s.findOperation(values)
	if err != nil {
		return renderRefusal(err), nil
	}

	return renderReply(s.describeOperationSchema(op), "operation"), nil
}

func (s *Server) describeOperationSchema(op *leaflow.Operation) map[string]any {
	reply := map[string]any{
		"service":      op.Service(),
		"operation":    op.Name(),
		"method":       op.Method(),
		"path":         op.Path(),
		"arguments":    s.operationSchema(op),
		"command_line": op.Command(),
	}

	if op.Summary() != "" {
		reply["summary"] = op.Summary()
	}

	if op.Details() != "" {
		reply["description"] = op.Details()
	}

	if group := op.Group(); group != "" {
		reply["group"] = group
	}

	if op.Deprecated() {
		reply["deprecated"] = true
	}

	if note := retirementNote(op.Service(), op.Name()); note != "" {
		reply["retirement"] = note
	}

	if note := securityNote(op.Service(), op.Name()); note != "" {
		reply["security_note"] = note
	}

	// Authentication follows the operation's contract, not its service.
	if !op.RequiresAuth() {
		reply["credential"] = "none; works without signing in"
	} else if op.AccountToken() {
		reply["credential"] = "access token; works without a project selected"
	} else {
		reply["credential"] = "scoped token; acts in the project the token names"
	}

	return reply
}

func retirementNote(service, operation string) string {
	if service == "compute" && operation == "run-instance-command" {
		return instanceCommandRetirement
	}
	return ""
}

func securityNote(service, operation string) string {
	if service == "vault" && strings.HasPrefix(operation, "reveal-") {
		return vaultRevealSecurityNote
	}
	return ""
}

func (s *Server) handleCallOperation(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	values, err := decodeArguments(req.Params.Arguments)
	if err != nil {
		return renderRefusal(err), nil
	}

	service, _ := values["service"].(string)
	operation, _ := values["operation"].(string)

	call, err := readCallArguments(values)
	if err != nil {
		return renderRefusal(err), nil
	}

	return s.call(ctx, service, operation, call), nil
}

func (s *Server) findOperation(values map[string]any) (*leaflow.Operation, error) {
	service, ok := values["service"].(string)
	if !ok || service == "" {
		return nil, fmt.Errorf("service is required; one of %s", strings.Join(s.listServices(), ", "))
	}

	id, ok := values["operation"].(string)
	if !ok || id == "" {
		return nil, fmt.Errorf("operation is required; see %s or %s", toolListOperations, toolSearchOperations)
	}

	return s.client.Operation(service, id)
}

func readCallArguments(values map[string]any) (map[string]any, error) {
	raw, ok := values["arguments"]
	if !ok || raw == nil {
		return map[string]any{}, nil
	}

	call, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("arguments must be an object")
	}

	return call, nil
}

func buildEnum(values []string) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}

	return out
}
