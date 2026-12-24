package tool

import (
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/nvcnvn/agent-loop/core"
)

// Add registers fn as the tool def describes; def.InputSchema is derived from In unless it is set,
// and an Out that is neither a Result nor a *Result is the result's JSON output.
func Add[In, Out any](r *Registry, def core.ToolDefinition, fn func(context.Context, Call, In) (Out, error)) error {
	if fn == nil {
		return fmt.Errorf("tool %s: no function", def.Name)
	}
	if len(def.InputSchema) == 0 {
		schemas := maps.Clone(asText)
		if err := addTextTypes(reflect.TypeFor[In](), schemas, map[reflect.Type]bool{}); err != nil {
			return fmt.Errorf("tool %s: input: %w", def.Name, err)
		}
		schema, err := jsonschema.For[In](&jsonschema.ForOptions{TypeSchemas: schemas})
		if err != nil {
			return fmt.Errorf("tool %s: input: %w", def.Name, err)
		}
		if schema.Type != "object" {
			return fmt.Errorf("tool %s: input: %T is not a JSON object", def.Name, *new(In))
		}
		if def.InputSchema, err = json.Marshal(schema); err != nil {
			return fmt.Errorf("tool %s: input: %w", def.Name, err)
		}
	}
	return r.Register(def, ExecutorFunc(func(ctx context.Context, call Call) (Result, error) {
		var in In
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return Result{}, err
		}
		out, err := fn(ctx, call, in)
		if err != nil {
			return Result{}, err
		}
		switch res := any(out).(type) {
		case Result:
			return res, nil
		case *Result:
			if res != nil {
				return *res, nil
			}
		}
		raw, err := json.Marshal(out)
		return Result{Output: raw}, err
	}))
}

// asText are the schemas of types that encoding/json does not read as their Go type looks.
var asText = map[reflect.Type]*jsonschema.Schema{
	reflect.TypeFor[time.Time]():       {Type: "string", Format: "date-time"},
	reflect.TypeFor[[]byte]():          {Type: "string", ContentEncoding: "base64"},
	reflect.TypeFor[json.RawMessage](): {},
	reflect.TypeFor[json.Number]():     {Type: "number"},
}

// addTextTypes adds the types in t that read themselves from text to schemas, and refuses those whose JSON only their code knows.
func addTextTypes(t reflect.Type, schemas map[reflect.Type]*jsonschema.Schema, seen map[reflect.Type]bool) error {
	if schemas[t] != nil || seen[t] {
		return nil
	}
	seen[t] = true
	switch p := reflect.PointerTo(t); {
	case p.Implements(reflect.TypeFor[json.Unmarshaler]()):
		return fmt.Errorf("%s reads its own JSON, so give an InputSchema", t)
	case p.Implements(reflect.TypeFor[encoding.TextUnmarshaler]()):
		schemas[t] = &jsonschema.Schema{Type: "string"}
		return nil
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		return addTextTypes(t.Elem(), schemas, seen)
	case reflect.Struct:
		for f := range t.Fields() {
			if name, options, _ := strings.Cut(f.Tag.Get("json"), ","); name == "-" && options == "" || !f.IsExported() && !f.Anonymous {
				continue
			} else if strings.Contains(options, "string") {
				return fmt.Errorf("field %s of %s is a number in text, so give an InputSchema", f.Name, t)
			}
			if err := addTextTypes(f.Type, schemas, seen); err != nil {
				return err
			}
		}
	}
	return nil
}
