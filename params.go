package harness

import "encoding/json"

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
type ParamSpec struct{ fields []Field }

// Object declares the arguments a tool accepts.
func Object(fields ...Field) ParamSpec { return ParamSpec{fields: fields} }

// NoParams declares a tool that takes no arguments.
func NoParams() ParamSpec { return ParamSpec{} }

// Fields exposes the declared fields, for help output.
func (s ParamSpec) Fields() []Field { return s.fields }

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
