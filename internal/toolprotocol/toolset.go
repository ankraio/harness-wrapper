// Package toolprotocol is the structured-output protocol every CLI harness backend uses
// for function calling. It renders the client's tools and the conversation into a prompt,
// asks the harness for exactly one JSON envelope, and validates the envelope's tool calls
// against the declared JSON schemas. Tools are never executed here: a valid call is
// returned to the client, which runs it and sends the result back as a tool message.
package toolprotocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/ankraio/harness-wrapper/internal/conversation"
)

var toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,64}$`)

// Toolset is the client's tool declarations with their compiled argument schemas.
type Toolset struct {
	definitions []conversation.ToolDefinition
	schemas     map[string]*jsonschema.Schema
}

// refusingLoader refuses every external reference, so a client-supplied schema cannot make
// the server read local files or fetch URLs through "$ref".
type refusingLoader struct{}

func (refusingLoader) Load(location string) (any, error) {
	return nil, fmt.Errorf("external schema references are not allowed: %s", location)
}

// CompileTools validates tool names and compiles each parameters schema. A tool without
// parameters accepts any JSON object.
func CompileTools(definitions []conversation.ToolDefinition) (*Toolset, error) {
	toolset := &Toolset{schemas: map[string]*jsonschema.Schema{}}
	for index, definition := range definitions {
		if !toolNamePattern.MatchString(definition.Name) {
			return nil, fmt.Errorf("tools[%d]: name %q must be 1-64 characters of letters, digits, '_', '.' or '-'", index, definition.Name)
		}
		if _, duplicate := toolset.schemas[definition.Name]; duplicate {
			return nil, fmt.Errorf("tools[%d]: duplicate tool name %q", index, definition.Name)
		}
		parameters := bytes.TrimSpace(definition.Parameters)
		if len(parameters) == 0 || bytes.Equal(parameters, []byte("null")) {
			parameters = []byte(`{"type":"object"}`)
		}
		compiled, compileError := compileSchema(definition.Name, parameters)
		if compileError != nil {
			return nil, fmt.Errorf("tools[%d] (%s): invalid parameters schema: %w", index, definition.Name, compileError)
		}
		definition.Parameters = json.RawMessage(parameters)
		toolset.definitions = append(toolset.definitions, definition)
		toolset.schemas[definition.Name] = compiled
	}
	return toolset, nil
}

func compileSchema(name string, raw []byte) (*jsonschema.Schema, error) {
	document, decodeError := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if decodeError != nil {
		return nil, decodeError
	}
	if _, isObject := document.(map[string]any); !isObject {
		return nil, errors.New("the schema must be a JSON object")
	}
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(refusingLoader{})
	location := "urn:harness-wrapper:tool:" + name
	if addError := compiler.AddResource(location, document); addError != nil {
		return nil, addError
	}
	return compiler.Compile(location)
}

// Definitions returns the declared tools in declaration order.
func (toolset *Toolset) Definitions() []conversation.ToolDefinition {
	return toolset.definitions
}

// Has reports whether a tool with this name was declared.
func (toolset *Toolset) Has(name string) bool {
	_, found := toolset.schemas[name]
	return found
}

// ValidateArguments checks an arguments object against the named tool's schema.
func (toolset *Toolset) ValidateArguments(name string, arguments json.RawMessage) error {
	schema, found := toolset.schemas[name]
	if !found {
		return fmt.Errorf("unknown tool %q", name)
	}
	instance, decodeError := jsonschema.UnmarshalJSON(bytes.NewReader(arguments))
	if decodeError != nil {
		return fmt.Errorf("arguments are not valid JSON: %w", decodeError)
	}
	if validationError := schema.Validate(instance); validationError != nil {
		return errors.New(flattenValidationError(validationError))
	}
	return nil
}

func flattenValidationError(validationError error) string {
	var detailed *jsonschema.ValidationError
	if !errors.As(validationError, &detailed) {
		return validationError.Error()
	}
	printer := message.NewPrinter(language.English)
	var lines []string
	var walk func(node *jsonschema.ValidationError)
	walk = func(node *jsonschema.ValidationError) {
		if len(node.Causes) == 0 {
			location := "/" + strings.Join(node.InstanceLocation, "/")
			lines = append(lines, fmt.Sprintf("at %s: %s", location, node.ErrorKind.LocalizedString(printer)))
			return
		}
		for _, cause := range node.Causes {
			walk(cause)
		}
	}
	walk(detailed)
	if len(lines) == 0 {
		return validationError.Error()
	}
	return strings.Join(lines, "; ")
}
