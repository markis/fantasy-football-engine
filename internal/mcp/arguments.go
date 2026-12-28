package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// addTool registers a tool that takes the fields of In as its arguments. A tool whose
// arguments have defaults or limits brings an InputSchema made with argSchema; for any
// other, the schema is that of In.
//
// Only arguments that fit the schema reach run, with the defaults of those that the
// call leaves out. sdk.AddTool would do the same without fitArg, and return every
// result twice, as text and as structured content.
func addTool[In any](s *Server, tool *sdk.Tool, run func(context.Context, In) (any, error)) {
	schema, ok := tool.InputSchema.(*jsonschema.Schema)
	if !ok {
		schema = argSchema[In](nil)
		tool.InputSchema = schema
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	if err != nil {
		panic(fmt.Sprintf("input schema of the tool %s: %v", tool.Name, err))
	}
	s.add(tool, func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		args, err := decodeArgs(req.Params.Arguments)
		if err != nil {
			// They are not even an object. That is a protocol error, which clients need not
			// show the model. Any other mistake is a result, so that it can correct the call.
			return nil, invalidParams("invalid params")
		}
		if refusal := checkArgs(args, resolved); refusal != "" {
			return textResult(refusal, true), nil
		}
		value, err := runWith(ctx, args, run)
		return toolResult(tool.Name, value, err), nil
	})
}

// runWith runs a tool with args in the fields of its struct.
func runWith[In any](ctx context.Context, args map[string]any, run func(context.Context, In) (any, error)) (any, error) {
	var in In
	raw, err := json.Marshal(args)
	if err == nil {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		return nil, fmt.Errorf("read the arguments: %w", err)
	}
	return run(ctx, in)
}

// argSchema returns the schema of the arguments in the fields of In: the json tag names
// an argument, which is required without omitempty, and the jsonschema tag describes it.
// defaults has the values of arguments that a call may leave out. It panics on a mistake
// in either.
func argSchema[In any](defaults map[string]any) *jsonschema.Schema {
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(err)
	}
	for _, arg := range schema.Properties {
		// A slice or pointer may be null in Go. For a model, that is one more way to
		// leave the argument out, which checkArgs accepts for all of them.
		if len(arg.Types) == 2 && arg.Types[0] == "null" {
			arg.Type, arg.Types = arg.Types[1], nil
		}
	}
	for name, value := range defaults {
		raw, err := json.Marshal(value)
		if err != nil {
			panic(fmt.Sprintf("default of the argument %s: %v", name, err))
		}
		schema.Properties[name].Default = raw
	}
	return schema
}

// decodeArgs decodes the arguments of a call. Numbers stay as they are written: one that is
// too large for a float64 would fail here, where nothing names the argument.
func decodeArgs(raw json.RawMessage) (map[string]any, error) {
	var args map[string]any
	if len(raw) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&args); err != nil {
			return nil, fmt.Errorf("decode the arguments: %w", err)
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	return args, nil
}

// checkArgs fits the arguments of a call to the schema and adds the defaults. If they
// cannot fit, it returns what the model has to know to correct the call.
//
// An argument that is null counts as left out, because clients send it for those that they
// do not set. So does a blank string, except for a list, an argument with a pattern or an
// unknown argument: there the model may have failed to fill in a value, and a call that
// adds and drops players must not become one that only does half of it.
func checkArgs(args map[string]any, resolved *jsonschema.Resolved) string {
	schema := resolved.Schema()
	for name, value := range args {
		want := schema.Properties[name]
		text, isText := value.(string)
		blank := isText && strings.TrimSpace(text) == ""
		switch {
		case value == nil, blank && want != nil && want.Type != "array" && want.Pattern == "":
			delete(args, name)
		case want != nil:
			args[name] = fitArg(value, want)
		}
	}
	err := resolved.ApplyDefaults(&args)
	if err == nil {
		err = resolved.Validate(args)
	}
	if err != nil {
		return explainRefusal(args, schema, err)
	}
	return ""
}

// maxExactInt bounds the integers that a call can carry. From 2^53 on, a client that keeps
// numbers as float64, as JavaScript does, may have sent a neighbor. The bound also holds for
// an integer in a string, so that the tools can add two of them without an overflow.
const maxExactInt = 1 << 53

// inexactNumber stands for a number that is too large to be exact. It fits no schema.
type inexactNumber struct{}

// fitArg returns value in the type that the schema wants, if it can only mean one thing:
// an id that is a whole number becomes a string, and a string of digits an integer. A
// number is read as a float64, which drops a fraction that is too small for it. Anything
// else stays as it is, for the validator to refuse.
func fitArg(value any, want *jsonschema.Schema) any {
	switch value := value.(type) {
	case json.Number:
		number, err := value.Float64()
		whole := math.Trunc(number) == number
		switch {
		case err != nil || whole && math.Abs(number) >= maxExactInt:
			return inexactNumber{}
		case whole && want.Type == "string":
			return strconv.FormatInt(int64(number), 10)
		}
		return number
	case string:
		number, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err == nil && want.Type == "integer" && math.Abs(float64(number)) < maxExactInt {
			return number
		}
	case []any:
		if want.Items != nil {
			for i, item := range value {
				value[i] = fitArg(item, want.Items)
			}
		}
	}
	return value
}

// explainRefusal names every argument that is missing, unknown or wrong. The error of
// the validator only has the first problem that it came across.
func explainRefusal(args map[string]any, schema *jsonschema.Schema, err error) string {
	var missing, invalid, problems []string
	for _, name := range schema.Required {
		if _, sent := args[name]; !sent {
			missing = append(missing, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if want := schema.Properties[name]; want == nil {
			invalid = append(invalid, name+" is unknown")
		} else if !fits(args[name], want) {
			invalid = append(invalid, name+" must match "+rules(want))
		}
	}
	if len(missing) > 0 {
		problems = append(problems, missingArgsText+strings.Join(missing, ", "))
	}
	if len(invalid) > 0 {
		problems = append(problems, invalidArgsText+strings.Join(invalid, "; "))
	}
	if len(problems) == 0 {
		return invalidArgsText + err.Error()
	}
	return strings.Join(problems, "; ")
}

func fits(value any, want *jsonschema.Schema) bool {
	resolved, err := want.Resolve(nil)
	return err == nil && resolved.Validate(value) == nil
}

// rules returns the schema of an argument without what is no rule for its value.
func rules(arg *jsonschema.Schema) string {
	bare := *arg
	bare.Description, bare.Default = "", nil
	raw, err := json.Marshal(bare)
	if err != nil {
		return err.Error()
	}
	return string(raw)
}
