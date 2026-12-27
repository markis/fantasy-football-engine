package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// everyKind has an argument of every kind that the tools take.
type everyKind struct {
	ID     string   `json:"id,omitempty"     jsonschema:"An id"`
	IDs    []string `json:"ids,omitempty"`
	Count  int      `json:"count,omitempty"`
	Share  float64  `json:"share,omitempty"`
	Flag   *bool    `json:"flag,omitempty"`
	Format string   `json:"format,omitempty"`
}

// needsBoth requires all of its arguments.
type needsBoth struct {
	ID  string   `json:"id"`
	IDs []string `json:"ids"`
}

// newArgsServer returns a server with two tools that answer with the arguments they
// got: "kinds" takes everyKind, "needs" takes needsBoth.
func newArgsServer(t *testing.T) *Server {
	t.Helper()
	s := New(":0", nil, &Config{})
	schema := argSchema[everyKind](map[string]any{"count": 3})
	schema.Properties["format"].Enum = []any{"long", "short"}
	schema.Properties["ids"].MaxItems = new(2)
	addTool(s, &sdk.Tool{Name: "kinds", InputSchema: schema, Annotations: readOnly},
		func(_ context.Context, in everyKind) (any, error) { return in, nil })
	addTool(s, &sdk.Tool{Name: "needs"},
		func(_ context.Context, in needsBoth) (any, error) { return in, nil })
	return s
}

// A model writes the same value in several ways. Those that can only mean one thing
// are accepted.
func TestArgumentsAreFittedToTheSchema(t *testing.T) {
	s := newArgsServer(t)
	for args, want := range map[string]string{
		`{"count":7}`:                  `{"count":7}`,
		`{"count":7.0}`:                `{"count":7}`,
		`{"count":"7"}`:                `{"count":7}`,
		`{"count":" -7 "}`:             `{"count":-7}`,
		`{"count":9007199254740991}`:   `{"count":9007199254740991}`,
		`{"count":"9007199254740991"}`: `{"count":9007199254740991}`,
		`{"id":42}`:                    `{"id":"42","count":3}`,
		`{"id":4.2e1}`:                 `{"id":"42","count":3}`,
		`{"id":"42"}`:                  `{"id":"42","count":3}`,
		`{"id":9007199254740991}`:      `{"id":"9007199254740991","count":3}`,
		`{"id":"1048273645182734336"}`: `{"id":"1048273645182734336","count":3}`,
		`{"id":" a "}`:                 `{"id":" a ","count":3}`,
		`{"ids":[1,"2"]}`:              `{"ids":["1","2"],"count":3}`,
		`{"share":1}`:                  `{"count":3,"share":1}`,
		`{"share":0.5}`:                `{"count":3,"share":0.5}`,
		`{"flag":false}`:               `{"count":3,"flag":false}`,
		`{"format":"short"}`:           `{"count":3,"format":"short"}`,

		// null and blank stand for an argument that is left out, and only that gets the default.
		`{}`: `{"count":3}`,
		`{"id":null,"ids":null,"count":null,"share":null,"flag":null,"format":null}`: `{"count":3}`,
		`{"id":"","count":" ","share":"","flag":"","format":"\t"}`:                   `{"count":3}`,
		`{"other":null}`: `{"count":3}`,
		`{"count":0}`:    `{}`,
		`{"ids":[]}`:     `{"count":3}`,
		`null`:           `{"count":3}`,
	} {
		if got, isError := callToolOverHTTP(t, s, "kinds", args); isError || got != want {
			t.Errorf("%s: got %s (error: %v), want %s", args, got, isError, want)
		}
	}
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"kinds"}}`)
	if result, _ := resp["result"].(map[string]any); result == nil || result[isErrorKey] == true {
		t.Errorf("a call without arguments: got %v", resp)
	}
}

func TestArgumentsThatDoNotFitAreRefused(t *testing.T) {
	s := newArgsServer(t)
	for arg, values := range map[string][]string{
		// A number from 2^53 on may have lost digits on its way.
		"count": {
			`7.5`, `"7.5"`, `"7.0"`, `"x"`, `true`, `[7]`, `{}`, `1e30`, `9007199254740992`, `1e400`,
			// The bound also holds for an integer in a string: a tool could overflow with more.
			`"9007199254740992"`, `"-9007199254740992"`, `"9223372036854775808"`,
		},
		"id": {`7.5`, `true`, `["42"]`, `{}`, `1048273645182734336`, `9007199254740992`, `-1e30`, `1e400`},
		"ids": {
			`"1"`, `1`, `{}`, `[null]`, `["1",null]`, `[7.5]`, `[true]`, `[["1"]]`, `[1048273645182734336]`, `[1e400]`, `["1","2","3"]`,
			// Blank could stand for a value that the model did not find. Without the list,
			// a tool that adds and drops players would only drop some.
			`""`, `" "`,
		},
		"share":  {`"0.5"`, `true`, `[0.5]`, `1e400`},
		"flag":   {`"true"`, `1`, `0`, `[true]`},
		"format": {`"medium"`, `1`, `["long"]`},
		"other":  {`1`, `"x"`, `false`, `{}`, `""`, `[]`},
		"Count":  {`7`}, // the JSON package alone would take it for count
	} {
		for _, value := range values {
			args := `{"` + arg + `":` + value + `}`
			got, isError := callToolOverHTTP(t, s, "kinds", args)
			if !isError || !strings.HasPrefix(got, "invalid argument(s): "+arg+" ") {
				t.Errorf("%s: got %q (error: %v), want an error that names %s", args, got, isError, arg)
			}
		}
	}
}

// One answer has to be enough for the model to correct its call.
func TestRefusalNamesEverythingThatIsWrong(t *testing.T) {
	s := newArgsServer(t)
	for _, tt := range []struct{ tool, args, want string }{
		{
			"kinds", `{"other":1,"format":"medium","count":"x","id":"42"}`,
			`invalid argument(s): count must match {"type":"integer"}; ` +
				`format must match {"type":"string","enum":["long","short"]}; other is unknown`,
		},
		{"kinds", `{"id":1048273645182734336}`, `invalid argument(s): id must match {"type":"string"}`},
		{"needs", `{}`, `missing required argument(s): id, ids`},
		{"needs", `{"id":" ","ids":null}`, `missing required argument(s): id, ids`},
		{"needs", `{"id":"1"}`, `missing required argument(s): ids`},
		{"needs", `{"Id":"1","ids":["1"]}`, `missing required argument(s): id; invalid argument(s): Id is unknown`},
	} {
		if got, isError := callToolOverHTTP(t, s, tt.tool, tt.args); !isError || got != tt.want {
			t.Errorf("%s %s:\n got %s (error: %v)\nwant %s", tt.tool, tt.args, got, isError, tt.want)
		}
	}
}

// A rule about the arguments as a whole belongs to none of them.
func TestRefusalByARuleOfNoArgument(t *testing.T) {
	s := New(":0", nil, &Config{})
	schema := argSchema[everyKind](nil)
	schema.MinProperties = new(1)
	addTool(s, &sdk.Tool{Name: "any", InputSchema: schema}, func(_ context.Context, in everyKind) (any, error) { return in, nil })
	if got, isError := callToolOverHTTP(t, s, "any", `{}`); !isError || !strings.Contains(got, "minProperties") {
		t.Errorf("got %q (error: %v), want an error about minProperties", got, isError)
	}
}

func TestTypedToolRejectsArgumentsThatAreNoObject(t *testing.T) {
	s := newArgsServer(t)
	for _, args := range []string{`[]`, `"x"`, `5`, `true`} {
		resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"kinds","arguments":`+args+`}}`)
		rpcErr, _ := resp["error"].(map[string]any)
		if rpcErr["code"] != any(float64(-32602)) {
			t.Errorf("arguments %s: got %v, want the error -32602", args, resp)
		}
	}
}

// The model reads the result as text. A structured copy would double what every
// later turn has to carry.
func TestTypedToolReturnsOnlyText(t *testing.T) {
	resp := postMCP(t, newArgsServer(t),
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"kinds","arguments":{"id":"1"}}}`)
	result, _ := resp["result"].(map[string]any)
	if _, found := result["structuredContent"]; found || result[contentKey] == nil {
		t.Errorf("got %v, want only text", result)
	}
}

func TestTypedToolListsItsSchema(t *testing.T) {
	tools := listTools(t, connectClient(t, newArgsServer(t)))
	for name, want := range map[string]string{
		"kinds": `{"additionalProperties":false,"properties":{` +
			`"count":{"default":3,"type":"integer"},"flag":{"type":"boolean"},"format":{"enum":["long","short"],"type":"string"},` +
			`"id":{"description":"An id","type":"string"},"ids":{"items":{"type":"string"},"maxItems":2,"type":"array"},` +
			`"share":{"type":"number"}},"type":"object"}`,
		"needs": `{"additionalProperties":false,"properties":{` +
			`"id":{"type":"string"},"ids":{"items":{"type":"string"},"type":"array"}},"required":["id","ids"],"type":"object"}`,
	} {
		got, err := json.Marshal(tools[name].InputSchema)
		if err != nil || string(got) != want {
			t.Errorf("%s (%v):\n got %s\nwant %s", name, err, got, want)
		}
	}
}

// A mistake in a default must not wait for a call that needs it.
func TestTypedToolPanicsOnAWrongDefault(t *testing.T) {
	for name, defaults := range map[string]map[string]any{
		"wrong type":       {"count": "many"},
		"unknown argument": {"counts": 3},
		"no JSON value":    {"count": func() {}},
	} {
		func() {
			defer func() {
				if reason := recover(); reason == nil {
					t.Errorf("%s: the tool was registered", name)
				}
			}()
			addTool(New(":0", nil, &Config{}), &sdk.Tool{Name: "bad", InputSchema: argSchema[everyKind](defaults)},
				func(_ context.Context, in everyKind) (any, error) { return in, nil })
		}()
	}
}
