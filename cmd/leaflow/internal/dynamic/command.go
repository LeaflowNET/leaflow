package dynamic

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/LeaflowNET/leaflow/pkg/leaflow"
	"github.com/LeaflowNET/leaflow/pkg/naming"
	"github.com/LeaflowNET/leaflow/pkg/output"
	"github.com/LeaflowNET/leaflow/pkg/spec"
	"github.com/LeaflowNET/leaflow/pkg/transport"
)

// Runtime holds what generated commands need at run time.
//
// It is passed as a pointer because the tree is built before flags are parsed,
// and --output is not known until after; commands read these fields when they
// run, not when they are created.
type Runtime struct {
	Client     *transport.Client
	Printer    *output.Printer
	ConsoleURL string
}

func NewCommand(use string, op *spec.Operation, rt *Runtime) *cobra.Command {
	binding := Bind(op)

	cmd := &cobra.Command{
		Use:           commandUsage(use, binding),
		Short:         writeSummary(op),
		Long:          writeDetails(op, binding),
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	if op.Deprecated {
		cmd.Deprecated = "this operation is marked deprecated"
	}

	binding.Register(cmd)

	// Filenames are never a valid id, and offering them is worse than offering
	// nothing: it answers a question nobody asked. No candidates are suggested
	// because the contract does not say where they would come from — deriving
	// that from the path would be right often enough to be relied on and wrong
	// often enough to mislead.
	cmd.ValidArgsFunction = func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		return run(cmd, args, binding, rt)
	}

	return cmd
}

func run(cmd *cobra.Command, args []string, binding *Binding, rt *Runtime) error {
	path, query, header, body, err := binding.Values(cmd, args)
	if err != nil {
		return err
	}

	files, err := prepareLocalFiles(binding.Operation.FileFields(), body)
	if err != nil {
		return err
	}

	var stream io.Writer
	if fields, ok := body.(map[string]any); ok && fields["stream"] == true {
		stream = cmd.OutOrStdout()
	}
	result, _, err := rt.Client.Do(cmd.Context(), &transport.Request{
		Operation: binding.Operation,
		Path:      fillPath(binding, path),
		Query:     url.Values(query),
		Header:    header,
		Body:      body,
		Files:     files,
		Stream:    stream,
	})
	if err != nil {
		return err
	}

	if _, streamed := result.(transport.Streamed); streamed {
		return nil
	}

	// A 204 prints something rather than nothing: an empty screen after a
	// command looks like it did not run.
	if result == nil {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "ok")

		return err
	}

	if err := rt.Printer.Print(result); err != nil {
		return err
	}

	if rt.Printer.Notice != nil {
		if target := leaflow.FindCheckoutURL(rt.ConsoleURL, binding.Operation.Service, binding.Operation.ID, result); target != "" {
			fmt.Fprintf(rt.Printer.Notice, "complete checkout in your browser: %s\n", target)
		}
	}

	return nil
}

type localFile string

func (f localFile) Open(context.Context) (io.ReadCloser, error) {
	return os.Open(string(f))
}

func prepareLocalFiles(fileFields map[string]bool, body any) (map[string][]transport.File, error) {
	if len(fileFields) == 0 {
		return nil, nil
	}
	fields, ok := body.(map[string]any)
	if !ok {
		return nil, nil
	}
	uploads := map[string][]transport.File{}
	for name, repeated := range fileFields {
		raw, present := fields[name]
		if !present || raw == nil {
			continue
		}
		var paths []string
		if repeated {
			items, ok := raw.([]any)
			if !ok {
				return nil, fmt.Errorf("--%s must be one or more file paths", naming.Kebab(name))
			}
			for _, item := range items {
				text, ok := item.(string)
				if !ok || strings.TrimSpace(text) == "" {
					return nil, fmt.Errorf("--%s requires non-empty file paths", naming.Kebab(name))
				}
				paths = append(paths, text)
			}
		} else {
			text, ok := raw.(string)
			if !ok || strings.TrimSpace(text) == "" {
				return nil, fmt.Errorf("--%s requires a file path", naming.Kebab(name))
			}
			paths = []string{text}
		}

		filenames := make([]any, 0, len(paths))
		for _, item := range paths {
			target := strings.TrimPrefix(strings.TrimSpace(item), "@")
			info, err := os.Stat(target)
			if err != nil {
				return nil, fmt.Errorf("--%s: %w", naming.Kebab(name), err)
			}
			if info.IsDir() {
				return nil, fmt.Errorf("--%s: %s is a directory", naming.Kebab(name), target)
			}
			filename := filepath.Base(target)
			mediaType, _, _ := mime.ParseMediaType(mime.TypeByExtension(strings.ToLower(filepath.Ext(filename))))
			uploads[name] = append(uploads[name], transport.File{
				Filename:  filename,
				MediaType: mediaType,
				Source:    localFile(target),
			})
			filenames = append(filenames, filename)
		}
		if repeated {
			fields[name] = filenames
		} else {
			fields[name] = filenames[0]
		}
	}
	return uploads, nil
}

func fillPath(binding *Binding, values []string) string {
	path := binding.Operation.Path

	for i, parameter := range binding.Path {
		if i >= len(values) {
			break
		}

		// Escaped, not concatenated: a value containing / or a space would
		// otherwise point the request somewhere else.
		path = strings.ReplaceAll(path, "{"+parameter.Name+"}", url.PathEscape(values[i]))
	}

	return path
}

func commandUsage(name string, binding *Binding) string {
	parts := []string{name}

	for _, parameter := range binding.Path {
		parts = append(parts, "<"+naming.Kebab(parameter.Name)+">")
	}

	return strings.Join(parts, " ")
}

// describeArguments spells out each positional argument.
//
// The usage line says <modelId> and nothing else, which does not say whether
// that is a name, a UUID, or something with a length limit. Everything printed
// here is already in the contract; none of it is inferred.
func describeArguments(binding *Binding) string {
	if len(binding.Path) == 0 {
		return ""
	}

	var builder strings.Builder

	builder.WriteString("Arguments:\n")

	for _, parameter := range binding.Path {
		constraint := describeSchema(readParameterSchema(parameter))

		description := cutAtSentence(parameter.Description)
		if description == "" {
			description = cutAtSentence(readSchemaDescription(readParameterSchema(parameter)))
		}

		fmt.Fprintf(&builder, "  %-22s %s", "<"+naming.Kebab(parameter.Name)+">", constraint)

		if description != "" {
			fmt.Fprintf(&builder, " — %s", description)
		}

		builder.WriteString("\n")
	}

	return builder.String()
}

func writeSummary(op *spec.Operation) string {
	if op.Summary != "" {
		return op.Summary
	}

	return op.Method + " " + op.Path
}

// writeDetails ends with the operationId, method and path: those are what you match
// against backend logs or API docs, and there is no other way back to the
// operationId from a command name.
func writeDetails(op *spec.Operation, binding *Binding) string {
	var builder strings.Builder

	if op.Summary != "" {
		builder.WriteString(op.Summary)
		builder.WriteString("\n\n")
	}

	if op.Description != "" {
		builder.WriteString(strings.TrimSpace(op.Description))
		builder.WriteString("\n\n")
	}

	if arguments := describeArguments(binding); arguments != "" {
		builder.WriteString(arguments)
		builder.WriteString("\n")
	}

	fmt.Fprintf(&builder, "operation: %s (%s %s)", op.ID, op.Method, op.Path)

	if op.Credential == spec.AccountToken {
		builder.WriteString("\ncredential: access token (no project needed)")
	} else if op.Credential == spec.NoCredential {
		builder.WriteString("\ncredential: none")
	} else {
		builder.WriteString("\ncredential: scoped token (project required)")
	}

	return builder.String()
}
