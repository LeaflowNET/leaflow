package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/LeaflowNET/leaflow/pkg/leaflow"
)

const (
	// maxMachineCommandBytes matches Fleet RunCommandRequest.command's 65536-byte cap.
	maxMachineCommandBytes = 65536
	maxSecretEnvBindings   = 32
	redactedPlaceholder    = "[REDACTED]"
	minRedactBytes         = 4
	minMultilineLineBytes  = 12
)

var (
	envVarPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	uuidPattern   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// blockedEnvVars stops secret_env from overwriting loader, PATH, or shell startup hooks.
var blockedEnvVars = map[string]struct{}{
	"BASH_ENV":              {},
	"CDPATH":                {},
	"DYLD_FRAMEWORK_PATH":   {},
	"DYLD_INSERT_LIBRARIES": {},
	"DYLD_LIBRARY_PATH":     {},
	"ENV":                   {},
	"HOME":                  {},
	"IFS":                   {},
	"LD_AUDIT":              {},
	"LD_LIBRARY_PATH":       {},
	"LD_PRELOAD":            {},
	"NODE_OPTIONS":          {},
	"PATH":                  {},
	"PERL5OPT":              {},
	"PROMPT_COMMAND":        {},
	"PYTHONSTARTUP":         {},
	"RUBYOPT":               {},
	"SHELL":                 {},
	"USER":                  {},
}

var revealOpBySecretType = map[string]string{
	"login":           "reveal-login",
	"basic_auth":      "reveal-basic-auth",
	"api_key":         "reveal-api-key",
	"kv_secret":       "reveal-kv-secret",
	"ssh_key":         "reveal-ssh-key",
	"tls_certificate": "reveal-tls-certificate",
	"docker_registry": "reveal-docker-registry",
	"secure_note":     "reveal-secure-note",
}

type secretBinding struct {
	envName  string
	secretID string
	field    string
}

func (s *Server) supportsSecretEnv() bool {
	return !s.client.ReadOnly() && s.hasService("fleet") && s.hasService("vault")
}

func (s *Server) operationSchema(op *leaflow.Operation) map[string]any {
	schema := op.Schema()
	if op.Service() != "fleet" || op.Name() != "run-machine-command" || !s.supportsSecretEnv() {
		return schema
	}

	copied := maps.Clone(schema)
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return schema
	}

	nextProps := maps.Clone(props)
	nextProps["secret_env"] = map[string]any{
		"type": "object",
		"description": "Optional map of POSIX environment variable names to Vault secret references " +
			"(\"<secret_id>#<field>\", or \"<secret_id>\" for single-value secrets such as api_key, ssh_key, or secure_note). " +
			"Resolved locally from Vault inside this MCP server, exported with POSIX single-quoting before command runs, " +
			"and automatically redacted from stdout, stderr and errors so plaintext never enters model context. " +
			"Foreground only (body.background must be omitted or false).",
		"additionalProperties": map[string]any{
			"type": "string",
		},
	}
	copied["properties"] = nextProps

	return copied
}

func parseSecretEnv(raw any) ([]secretBinding, error) {
	if raw == nil {
		return nil, nil
	}

	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New(`secret_env must be an object mapping environment variable names to Vault references such as "<secret_id>#<field>"`)
	}

	if len(obj) == 0 {
		return nil, nil
	}

	if len(obj) > maxSecretEnvBindings {
		return nil, fmt.Errorf("at most %d secret_env entries are allowed in one command", maxSecretEnvBindings)
	}

	names := make([]string, 0, len(obj))
	for name := range obj {
		names = append(names, name)
	}
	sort.Strings(names)

	bindings := make([]secretBinding, 0, len(names))
	for _, envName := range names {
		if !envVarPattern.MatchString(envName) {
			return nil, fmt.Errorf("secret_env key %q must match ^[A-Za-z_][A-Za-z0-9_]*$", envName)
		}

		if _, blocked := blockedEnvVars[strings.ToUpper(envName)]; blocked {
			return nil, fmt.Errorf("environment variable %q cannot be overridden via secret_env", envName)
		}

		rawRef, isStr := obj[envName].(string)
		if !isStr {
			return nil, fmt.Errorf(`secret_env[%q] must be a string Vault reference such as "<secret_id>#<field>"`, envName)
		}

		trimmed := strings.TrimSpace(rawRef)
		if trimmed == "" {
			return nil, fmt.Errorf("secret_env[%q] must not be empty", envName)
		}

		secretID, field, hasHash := strings.Cut(trimmed, "#")
		secretID = strings.TrimSpace(secretID)
		field = strings.TrimSpace(field)
		if secretID == "" || (hasHash && field == "") {
			return nil, fmt.Errorf(`secret_env[%q] = %q must use "<secret_id>#<field>" (or "<secret_id>" for single-value secrets)`, envName, rawRef)
		}
		if !uuidPattern.MatchString(secretID) || secretID == "00000000-0000-0000-0000-000000000000" {
			return nil, fmt.Errorf(`secret_env[%q] = %q must reference a Vault secret UUID ("<secret_id>#<field>" or "<secret_id>")`, envName, rawRef)
		}

		bindings = append(bindings, secretBinding{
			envName:  envName,
			secretID: strings.ToLower(secretID),
			field:    field,
		})
	}

	return bindings, nil
}

type cachedSecret struct {
	id         string
	secretType string
	revealed   map[string]any
}

func (s *Server) resolveSecretEnv(ctx context.Context, bindings []secretBinding) (map[string][]byte, error) {
	resolved := make(map[string][]byte, len(bindings))
	cleanup := true
	defer func() {
		if cleanup {
			clearSecretMap(resolved)
		}
	}()

	cache := map[string]*cachedSecret{}

	for _, binding := range bindings {
		key := binding.secretID
		entry, ok := cache[key]
		if !ok {
			lookedUp, err := s.getVaultSecret(ctx, binding.secretID)
			if err != nil {
				return nil, fmt.Errorf("secret_env[%s]: %w", binding.envName, err)
			}
			entry = lookedUp
			cache[key] = entry
		}

		// Live TOTP codes come from generate-login-totp so sealed logins still work.
		if entry.secretType == "login" && binding.field == "totp_code" {
			code, err := s.generateVaultTOTP(ctx, entry.id)
			if err != nil {
				return nil, fmt.Errorf("secret_env[%s]: %w", binding.envName, err)
			}
			resolved[binding.envName] = []byte(code)
			continue
		}

		if entry.revealed == nil {
			revealed, err := s.revealVaultSecret(ctx, entry.secretType, entry.id)
			if err != nil {
				return nil, fmt.Errorf("secret_env[%s]: %w", binding.envName, err)
			}
			entry.revealed = revealed
		}

		val, err := extractVaultField(entry.secretType, entry.revealed, binding.secretID, binding.field)
		if err != nil {
			return nil, fmt.Errorf("secret_env[%s]: %w", binding.envName, err)
		}

		if slices.Contains(val, 0) {
			return nil, fmt.Errorf("secret_env[%s]: secret contains a NUL byte and cannot be exported", binding.envName)
		}

		copied := make([]byte, len(val))
		copy(copied, val)
		resolved[binding.envName] = copied
	}

	cleanup = false
	return resolved, nil
}

func (s *Server) getVaultSecret(ctx context.Context, secretID string) (*cachedSecret, error) {
	res, err := s.client.Call(ctx, leaflow.Call{
		Service:   "vault",
		Operation: "get-secret",
		Arguments: map[string]any{"secretId": secretID},
	})
	if err != nil {
		return nil, fmt.Errorf("get Vault secret %q: %w", secretID, err)
	}

	fields, ok := res.Value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Vault secret %q returned an unexpected metadata payload", secretID)
	}

	if status, _ := fields["status"].(string); status == "disabled" {
		return nil, fmt.Errorf("Vault secret %q is disabled", secretID)
	}

	secretType, _ := fields["type"].(string)
	if secretType == "" {
		return nil, fmt.Errorf("Vault secret %q has no type", secretID)
	}

	canonicalID, _ := fields["id"].(string)
	if canonicalID == "" {
		canonicalID = secretID
	}

	return &cachedSecret{
		id:         canonicalID,
		secretType: secretType,
	}, nil
}

func (s *Server) revealVaultSecret(ctx context.Context, secretType, secretID string) (map[string]any, error) {
	revealOp, ok := revealOpBySecretType[secretType]
	if !ok {
		return nil, fmt.Errorf("unsupported Vault secret type %q for %q", secretType, secretID)
	}

	res, err := s.client.Call(ctx, leaflow.Call{
		Service:   "vault",
		Operation: revealOp,
		Arguments: map[string]any{"secretId": secretID},
	})
	if err != nil {
		return nil, fmt.Errorf("reveal Vault %s %q: %w", secretType, secretID, err)
	}

	fields, ok := res.Value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Vault %s %q returned an unexpected reveal payload", secretType, secretID)
	}

	return fields, nil
}

func (s *Server) generateVaultTOTP(ctx context.Context, secretID string) (string, error) {
	res, err := s.client.Call(ctx, leaflow.Call{
		Service:   "vault",
		Operation: "generate-login-totp",
		Arguments: map[string]any{"secretId": secretID},
	})
	if err != nil {
		return "", fmt.Errorf("generate TOTP for %q: %w", secretID, err)
	}

	fields, ok := res.Value.(map[string]any)
	if !ok {
		return "", fmt.Errorf("Vault TOTP for %q returned an unexpected payload", secretID)
	}

	code, _ := fields["code"].(string)
	if code == "" {
		return "", fmt.Errorf("Vault TOTP for %q returned an empty code", secretID)
	}

	return code, nil
}

func extractVaultField(secretType string, revealed map[string]any, ref, requested string) ([]byte, error) {
	fields, defaultField := collectVaultFields(secretType, revealed)

	target := requested
	if target == "" {
		if defaultField == "" {
			return nil, fmt.Errorf("%q requires an explicit field (<secret_id>#<field>); available fields: %s", ref, formatKeyList(fields))
		}
		target = defaultField
	}

	if value, ok := fields[target]; ok && len(value) > 0 {
		return value, nil
	}

	return nil, fmt.Errorf("field %q is missing or empty on %q; available fields: %s", target, ref, formatKeyList(fields))
}

func collectVaultFields(secretType string, revealed map[string]any) (map[string][]byte, string) {
	out := map[string][]byte{}
	add := func(key, value string) {
		if value != "" {
			out[key] = []byte(value)
		}
	}
	readStr := func(key string) string {
		value, _ := revealed[key].(string)
		return value
	}
	addNested := func(containerKey string) {
		nested, ok := revealed[containerKey].(map[string]any)
		if !ok {
			return
		}
		for k, raw := range nested {
			if text, ok := raw.(string); ok {
				add(k, text)
			}
		}
	}

	switch secretType {
	case "login":
		add("username", readStr("username"))
		add("password", readStr("password"))
		add("totp", readStr("totp"))
		addNested("fields")
		return out, ""
	case "basic_auth":
		add("username", readStr("username"))
		add("password", readStr("password"))
		return out, ""
	case "api_key":
		add("provider", readStr("provider"))
		add("token", readStr("token"))
		addNested("fields")
		if readStr("token") != "" {
			return out, "token"
		}
		return out, ""
	case "kv_secret":
		addNested("data")
		return out, ""
	case "ssh_key":
		priv := readStr("private_key")
		add("private_key", priv)
		add("ssh-privatekey", priv)
		add("passphrase", readStr("passphrase"))
		add("public_key", readStr("public_key"))
		return out, "private_key"
	case "tls_certificate":
		cert := readStr("certificate")
		priv := readStr("private_key")
		ca := readStr("ca_certificate")
		add("certificate", cert)
		add("tls.crt", cert)
		add("private_key", priv)
		add("tls.key", priv)
		add("ca_certificate", ca)
		add("ca.crt", ca)
		return out, ""
	case "docker_registry":
		server := readStr("server")
		username := readStr("username")
		password := readStr("password")
		email := readStr("email")
		dockerConfig := readStr("dockerconfigjson")
		if dockerConfig == "" {
			dockerConfig = buildDockerConfigJSON(server, username, password, email)
		}
		add("server", server)
		add("username", username)
		add("password", password)
		add("email", email)
		add("dockerconfigjson", dockerConfig)
		add(".dockerconfigjson", dockerConfig)
		return out, ""
	case "secure_note":
		add("content", readStr("content"))
		return out, "content"
	default:
		return out, ""
	}
}

func buildDockerConfigJSON(server, username, password, email string) string {
	if server == "" || username == "" || password == "" {
		return ""
	}
	entry := map[string]string{
		"username": username,
		"password": password,
		"auth":     base64.StdEncoding.EncodeToString([]byte(username + ":" + password)),
	}
	if email != "" {
		entry["email"] = email
	}
	encoded, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			server: entry,
		},
	})
	if err != nil {
		return ""
	}
	return string(encoded)
}

func formatKeyList(fields map[string][]byte) string {
	if len(fields) == 0 {
		return "(none)"
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

func wrapCommandWithSecretEnv(command string, resolved map[string][]byte) (string, []string, error) {
	names := make([]string, 0, len(resolved))
	for name := range resolved {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	for _, name := range names {
		val := resolved[name]
		if slices.Contains(val, 0) {
			return "", nil, fmt.Errorf("injected secret for %s contains a NUL byte and cannot be exported", name)
		}
		b.WriteString("export ")
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(shellSingleQuote(string(val)))
		b.WriteByte('\n')
	}
	b.WriteString(command)

	wrapped := b.String()
	if len(wrapped) > maxMachineCommandBytes {
		return "", nil, fmt.Errorf("command plus injected secret_env values exceeds the %d-byte machine command limit", maxMachineCommandBytes)
	}

	return wrapped, names, nil
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func buildSecretRedactor(resolved map[string][]byte) *strings.Replacer {
	seen := make(map[string]struct{}, len(resolved)*4)
	add := func(needle string) {
		if len(needle) < minRedactBytes {
			return
		}
		seen[needle] = struct{}{}
	}

	for _, raw := range resolved {
		text := string(raw)
		add(text)
		add(xmlEscapeText(text))
		trimmed := strings.TrimSpace(text)
		add(trimmed)
		add(xmlEscapeText(trimmed))
		if len(text) >= minRedactBytes {
			add(base64.StdEncoding.EncodeToString(raw))
			add(base64.RawStdEncoding.EncodeToString(raw))
			add(base64.URLEncoding.EncodeToString(raw))
			if escaped := url.QueryEscape(text); escaped != text {
				add(escaped)
				add(xmlEscapeText(escaped))
			}
		}
		if strings.Contains(text, "\n") {
			for line := range strings.SplitSeq(text, "\n") {
				cleanLine := strings.TrimSpace(line)
				if len(cleanLine) < minMultilineLineBytes {
					continue
				}
				if strings.HasPrefix(cleanLine, "-----BEGIN ") || strings.HasPrefix(cleanLine, "-----END ") {
					continue
				}
				add(cleanLine)
				add(xmlEscapeText(cleanLine))
			}
		}
	}

	if len(seen) == 0 {
		return nil
	}

	needles := make([]string, 0, len(seen))
	for needle := range seen {
		needles = append(needles, needle)
	}

	sort.Slice(needles, func(i, j int) bool {
		if len(needles[i]) != len(needles[j]) {
			return len(needles[i]) > len(needles[j])
		}
		return needles[i] < needles[j]
	})

	pairs := make([]string, 0, len(needles)*2)
	for _, needle := range needles {
		pairs = append(pairs, needle, redactedPlaceholder)
	}

	return strings.NewReplacer(pairs...)
}

func xmlEscapeText(value string) string {
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(value)); err != nil {
		return value
	}
	return b.String()
}

func redactValue(replacer *strings.Replacer, value any) any {
	if replacer == nil || value == nil {
		return value
	}

	switch typed := value.(type) {
	case string:
		return replacer.Replace(typed)
	case map[string]any:
		copied := make(map[string]any, len(typed))
		for k, v := range typed {
			copied[k] = redactValue(replacer, v)
		}
		return copied
	case []any:
		copied := make([]any, len(typed))
		for i, item := range typed {
			copied[i] = redactValue(replacer, item)
		}
		return copied
	default:
		return value
	}
}

func clearSecretMap(resolved map[string][]byte) {
	for k, v := range resolved {
		clear(v)
		delete(resolved, k)
	}
}

// decodeFleetCommandOutput turns standard Base64 UTF-8 command output from
// fleet/run-machine-command and fleet/read-machine-command-output into plain
// text so models can read command results directly.
func decodeFleetCommandOutput(service, operation string, value any) any {
	if service != "fleet" {
		return value
	}

	var keys []string
	switch operation {
	case "run-machine-command":
		keys = []string{"stdout", "stderr"}
	case "read-machine-command-output":
		keys = []string{"data"}
	default:
		return value
	}

	fields, ok := value.(map[string]any)
	if !ok {
		return value
	}

	var copied map[string]any
	ensureCopy := func() map[string]any {
		if copied == nil {
			copied = maps.Clone(fields)
		}
		return copied
	}

	for _, key := range keys {
		encoded, ok := fields[key].(string)
		if !ok || encoded == "" {
			continue
		}

		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			continue
		}

		target := ensureCopy()
		if utf8.Valid(decoded) {
			target[key] = string(decoded)
		} else {
			target[key+"_encoding"] = "base64"
		}
	}

	if copied != nil {
		return copied
	}

	return value
}
