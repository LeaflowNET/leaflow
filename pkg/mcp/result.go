package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LeaflowNET/leaflow/pkg/leaflow"
)

// call makes one request and renders whatever came back.
func (s *Server) call(ctx context.Context, service, operation string, args map[string]any) *sdk.CallToolResult {
	var (
		redactor     *strings.Replacer
		injectedVars []string
	)

	callArgs := args
	if service == "fleet" && operation == "run-machine-command" {
		if rawSecretEnv, present := args["secret_env"]; present {
			if rawSecretEnv == nil {
				forwarded := maps.Clone(args)
				delete(forwarded, "secret_env")
				callArgs = forwarded
			} else {
				prepared, replacer, vars, err := s.prepareFleetSecretEnvCall(ctx, args, rawSecretEnv)
				if err != nil {
					return renderRefusal(err)
				}
				callArgs = prepared
				redactor = replacer
				injectedVars = vars
			}
		}
	}

	result, err := s.client.Call(ctx, leaflow.Call{
		Service:   service,
		Operation: operation,
		Arguments: callArgs,
	})
	if err != nil {
		checkoutURL := s.findErrorCheckoutURL(service, operation, callArgs, err)
		return renderRefusalWithCheckoutURL(err, checkoutURL, redactor)
	}

	// A 204 carries no body, and an empty result reads as a call that did not
	// happen. Saying which status came back is what distinguishes "deleted" from
	// "returned nothing".
	if result.Value == nil {
		return renderReply(map[string]any{
			"ok":     true,
			"status": result.Status,
		}, "result")
	}

	value := decodeFleetCommandOutput(service, operation, result.Value)
	if redactor != nil {
		value = redactValue(redactor, value)
	}
	if len(injectedVars) > 0 {
		value = attachField(value, "injected_secret_env", toAnySlice(injectedVars))
	}
	if note := retirementNote(service, operation); note != "" {
		value = attachField(value, "retirement_note", note)
	}
	if checkoutURL := leaflow.FindCheckoutURL(s.consoleURL, service, operation, value); checkoutURL != "" {
		value = attachCheckoutURL(value, checkoutURL)
	}

	return renderReply(value, "result")
}

func (s *Server) prepareFleetSecretEnvCall(
	ctx context.Context,
	args map[string]any,
	rawSecretEnv any,
) (map[string]any, *strings.Replacer, []string, error) {
	if !s.supportsSecretEnv() {
		return nil, nil, nil, errors.New("secret_env requires both fleet and vault services to be enabled on this MCP server")
	}

	bindings, err := parseSecretEnv(rawSecretEnv)
	if err != nil {
		return nil, nil, nil, err
	}

	forwarded := maps.Clone(args)
	delete(forwarded, "secret_env")

	if len(bindings) == 0 {
		return forwarded, nil, nil, nil
	}

	body, ok := forwarded["body"].(map[string]any)
	if !ok {
		return nil, nil, nil, errors.New("body is required when secret_env is set")
	}

	if bg, _ := body["background"].(bool); bg {
		return nil, nil, nil, errors.New("secret_env is only supported for foreground commands (background: false) so stdout and stderr never persist unredacted")
	}

	command, _ := body["command"].(string)
	if strings.TrimSpace(command) == "" {
		return nil, nil, nil, errors.New("body.command is required when secret_env is set")
	}

	resolved, err := s.resolveSecretEnv(ctx, bindings)
	if err != nil {
		return nil, nil, nil, err
	}
	defer clearSecretMap(resolved)

	wrapped, names, err := wrapCommandWithSecretEnv(command, resolved)
	if err != nil {
		return nil, nil, nil, err
	}

	redactor := buildSecretRedactor(resolved)

	nextBody := maps.Clone(body)
	nextBody["command"] = wrapped
	forwarded["body"] = nextBody

	return forwarded, redactor, names, nil
}

func attachCheckoutURL(value any, checkoutURL string) any {
	fields, ok := value.(map[string]any)
	if !ok {
		return value
	}

	if existing, ok := fields["checkout_url"].(string); ok && existing != "" {
		return value
	}

	copied := maps.Clone(fields)
	copied["checkout_url"] = checkoutURL

	return copied
}

func attachField(value any, key string, fieldValue any) any {
	fields, ok := value.(map[string]any)
	if !ok {
		return value
	}

	copied := maps.Clone(fields)
	copied[key] = fieldValue

	return copied
}

func toAnySlice(values []string) []any {
	out := make([]any, 0, len(values))
	for _, v := range values {
		out = append(out, v)
	}
	return out
}

func (s *Server) findErrorCheckoutURL(service, _ string, args map[string]any, err error) string {
	if target := leaflow.FindErrorCheckoutURL(s.consoleURL, err); target != "" {
		return target
	}

	if service != "billing" || leaflow.Code(err) != "BILLING_INSUFFICIENT_FUNDS" {
		return ""
	}

	if sessionID, ok := args["checkoutSessionId"].(string); ok && sessionID != "" {
		return leaflow.CheckoutURL(s.consoleURL, leaflow.CheckoutTarget{SessionID: sessionID})
	}

	if invoiceID, ok := args["invoiceId"].(string); ok && invoiceID != "" {
		return leaflow.CheckoutURL(s.consoleURL, leaflow.CheckoutTarget{InvoiceID: invoiceID})
	}

	body, ok := args["body"].(map[string]any)
	if !ok {
		return ""
	}

	if orderIDs := extractStringSlice(body["order_ids"]); len(orderIDs) > 0 {
		return leaflow.CheckoutURL(s.consoleURL, leaflow.CheckoutTarget{OrderIDs: orderIDs})
	}

	if invoiceIDs := extractStringSlice(body["invoice_ids"]); len(invoiceIDs) > 0 {
		return leaflow.CheckoutURL(s.consoleURL, leaflow.CheckoutTarget{InvoiceID: invoiceIDs[0]})
	}

	return ""
}

func extractStringSlice(raw any) []string {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return nil
	}

	out := make([]string, 0, len(items))
	for _, item := range items {
		if value, ok := item.(string); ok && value != "" {
			out = append(out, value)
		}
	}

	return out
}

func renderReply(value any, root string) *sdk.CallToolResult {
	rendered, err := (&leaflow.Result{
		Value: value,
	}).XML(root)
	if err != nil {
		return renderRefusal(err)
	}

	return &sdk.CallToolResult{
		Content: []sdk.Content{
			&sdk.TextContent{
				Text: rendered,
			},
		},
	}
}

func renderRefusal(err error) *sdk.CallToolResult {
	return renderRefusalWithCheckoutURL(err, "", nil)
}

func renderRefusalWithCheckoutURL(err error, checkoutURL string, redactor *strings.Replacer) *sdk.CallToolResult {
	renderedErr := leaflow.RenderError(err, "error")
	if redactor != nil {
		renderedErr = redactor.Replace(renderedErr)
	}

	content := []sdk.Content{
		&sdk.TextContent{
			Text: renderedErr,
		},
	}

	if checkoutURL != "" {
		if rendered, renderErr := (&leaflow.Result{Value: checkoutURL}).XML("checkout_url"); renderErr == nil {
			content = append(content, &sdk.TextContent{
				Text: rendered,
			})
		}
	}

	return &sdk.CallToolResult{
		IsError: true,
		Content: content,
	}
}

func decodeArguments(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}

	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("arguments are not a JSON object: %w", err)
	}

	if decoded == nil {
		return map[string]any{}, nil
	}

	return decoded, nil
}
