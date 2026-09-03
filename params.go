package harness

import (
	"encoding/json"
	"sort"
)

// Field is one tool argument.
type Field struct {
	name     string
	kind     string
	desc     string
	enum     []string
	items    string
	required bool
}

// Text declares a string argument.
func Text(name, desc string) Field { return Field{name: name, kind: "string", desc: desc} }

// Number declares an integer argument.
func Number(name, desc string) Field { return Field{name: name, kind: "integer", desc: desc} }

// Flag declares a boolean argument.
func Flag(name, desc string) Field { return Field{name: name, kind: "boolean", desc: desc} }

// Choice declares a string argument constrained to a fixed set. Prefer it over
// Text wherever the set is known: it removes a whole class of retry.
func Choice(name, desc string, values ...string) Field {
	return Field{name: name, kind: "string", desc: desc, enum: values}
}

// Dict declares a free-form object argument, for things like header maps.
func Dict(name, desc string) Field { return Field{name: name, kind: "object", desc: desc} }

// List declares an array argument whose items are of the given JSON type.
func List(name, desc, itemType string) Field {
	return Field{name: name, kind: "array", desc: desc, items: itemType}
}

// Required marks the field mandatory.
func (f Field) Required() Field {
	f.required = true
	return f
}

// ParamSpec is a tool's argument list.
type ParamSpec struct {
	fields []Field
	// raw is a host-supplied JSON Schema, for tools whose shape already exists
	// somewhere else — an MCP server's tools/list, a generated OpenAPI client.
	// When set it is sent to the model verbatim and fields are derived from it
	// for help output, so the builders above stay the primary way to declare a
	// tool by hand.
	raw json.RawMessage
}

// Object declares the arguments a tool accepts.
func Object(fields ...Field) ParamSpec { return ParamSpec{fields: fields} }

// NoParams declares a tool that takes no arguments.
func NoParams() ParamSpec { return ParamSpec{} }

// Schema declares the arguments with a ready-made JSON Schema object. It exists
// for hosts that bridge tools from a system that already describes them — an
// MCP server, say — where re-declaring every argument by hand would drift from
// the source of truth. The schema is passed to the model unchanged; Fields
// reads the top-level properties back out of it so help output and code-mode
// signatures keep working. A schema that is not an object, or fails to parse,
// is treated as NoParams rather than sent broken to the model.
func Schema(raw json.RawMessage) ParamSpec {
	var probe struct {
		Type string `json:"type"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &probe) != nil || (probe.Type != "" && probe.Type != "object") {
		return ParamSpec{}
	}
	return ParamSpec{raw: append(json.RawMessage(nil), raw...)}
}

// Fields exposes the declared fields, for help output. For a Schema spec the
// fields are read from the schema's top-level properties.
func (s ParamSpec) Fields() []Field {
	if s.raw == nil {
		return s.fields
	}
	return fieldsFromSchema(s.raw)
}

// fieldsFromSchema projects the top-level properties of a JSON Schema object
// into Fields. Nested shapes are flattened to their JSON type: a property that
// is itself an object shows as "object", which is what the model sees too.
func fieldsFromSchema(raw json.RawMessage) []Field {
	var schema struct {
		Properties map[string]struct {
			Type        any    `json:"type"`
			Description string `json:"description"`
			Enum        []any  `json:"enum"`
			Items       struct {
				Type any `json:"type"`
			} `json:"items"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil
	}
	required := make(map[string]bool, len(schema.Required))
	for _, name := range schema.Required {
		required[name] = true
	}
	names := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		names = append(names, name)
	}
	sort.Strings(names)
	fields := make([]Field, 0, len(names))
	for _, name := range names {
		prop := schema.Properties[name]
		f := Field{name: name, kind: schemaType(prop.Type), desc: prop.Description, required: required[name]}
		for _, v := range prop.Enum {
			if str, ok := v.(string); ok {
				f.enum = append(f.enum, str)
			}
		}
		if f.kind == "array" {
			f.items = schemaType(prop.Items.Type)
		}
		fields = append(fields, f)
	}
	return fields
}

// schemaType reduces a JSON Schema "type" — a string or a list such as
// ["string","null"] — to the one non-null type name help output shows.
func schemaType(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && s != "null" {
				return s
			}
		}
	}
	return "string"
}

// Name, Kind, Description and IsRequired expose a field for rendering.
func (f Field) Name() string        { return f.name }
func (f Field) Kind() string        { return f.kind }
func (f Field) Description() string { return f.desc }
func (f Field) IsRequired() bool    { return f.required }
func (f Field) Choices() []string   { return f.enum }

// JSONSchema renders the spec for the model. Providers differ in how they wrap
// a schema but agree on the JSON Schema subset below, so this is the one place
// that shape is produced.
func (s ParamSpec) JSONSchema() json.RawMessage {
	if s.raw != nil {
		return s.raw
	}
	properties := make(map[string]any, len(s.fields))
	required := make([]string, 0, len(s.fields))

	for _, f := range s.fields {
		prop := map[string]any{"type": f.kind}
		if f.desc != "" {
			prop["description"] = f.desc
		}
		if len(f.enum) > 0 {
			prop["enum"] = f.enum
		}
		if f.kind == "array" {
			itemType := f.items
			if itemType == "" {
				itemType = "string"
			}
			prop["items"] = map[string]any{"type": itemType}
		}
		properties[f.name] = prop
		if f.required {
			required = append(required, f.name)
		}
	}

	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	// A hand-built map of primitives cannot fail to marshal; treating the error
	// as impossible keeps every tool declaration free of error handling.
	encoded, _ := json.Marshal(schema)
	return encoded
}
