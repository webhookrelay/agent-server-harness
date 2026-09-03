package harness

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchemaIsSentToTheModelVerbatim(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","description":"Bucket ID"},"limit":{"type":["integer","null"]}},"required":["id"]}`)
	spec := Schema(raw)
	assert.JSONEq(t, string(raw), string(spec.JSONSchema()))
}

func TestSchemaFieldsComeFromTheProperties(t *testing.T) {
	spec := Schema(json.RawMessage(`{
		"type":"object",
		"properties":{
			"status":{"type":"string","enum":["sent","failed"],"description":"Delivery status"},
			"ids":{"type":"array","items":{"type":"string"}},
			"bucket_id":{"type":"string"},
			"limit":{"type":["integer","null"]}
		},
		"required":["bucket_id"]
	}`))
	fields := spec.Fields()
	require.Len(t, fields, 4)

	byName := map[string]Field{}
	for _, f := range fields {
		byName[f.Name()] = f
	}
	assert.True(t, byName["bucket_id"].IsRequired())
	assert.False(t, byName["status"].IsRequired())
	assert.Equal(t, []string{"sent", "failed"}, byName["status"].Choices())
	assert.Equal(t, "Delivery status", byName["status"].Description())
	assert.Equal(t, "array", byName["ids"].Kind())
	assert.Equal(t, "integer", byName["limit"].Kind(), "a nullable union reads as its non-null type")
	// Sorted, so help output is stable across runs.
	assert.Equal(t, "bucket_id", fields[0].Name())
}

func TestSchemaRejectsNonObjectShapes(t *testing.T) {
	for _, raw := range []string{``, `not json`, `{"type":"string"}`} {
		spec := Schema(json.RawMessage(raw))
		assert.Empty(t, spec.Fields(), raw)
		assert.JSONEq(t, `{"type":"object","properties":{}}`, string(spec.JSONSchema()), raw)
	}
}

func TestSchemaCopiesItsInput(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{}}`)
	spec := Schema(raw)
	raw[0] = 'X'
	assert.JSONEq(t, `{"type":"object","properties":{}}`, string(spec.JSONSchema()))
}
