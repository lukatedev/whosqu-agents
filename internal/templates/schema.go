// Package templates loads hot-reloadable, data-only agent templates.
//
// A template is a directory (or embedded tree) with a closed template.yaml,
// Markdown persona, rules and knowledge files, optional media and an optional
// synthetic eval file. The loader never executes anything from a template: it
// validates the YAML against a closed JSON Schema, rejects unknown fields,
// checks every tool against the compiled tool catalog and refuses unsafe paths.
package templates

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
)

// SchemaVersion is the only template.yaml schema version this loader accepts.
const SchemaVersion = 1

// templateSchemaJSON is the closed schema of template.yaml: every object sets
// additionalProperties to false, so an unknown field is rejected.
const templateSchemaJSON = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "additionalProperties": false,
  "required": ["schema_version", "id", "name", "version", "kind", "language", "required_facts", "facts", "tools", "profiles"],
  "properties": {
    "schema_version": {"const": 1},
    "id": {"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{0,62}$"},
    "name": {"type": "string", "minLength": 1, "maxLength": 120},
    "description": {"type": "string", "maxLength": 600},
    "version": {"type": "string", "pattern": "^[0-9]+\\.[0-9]+\\.[0-9]+$"},
    "kind": {"enum": ["community", "demo", "commercial"]},
    "language": {"type": "string", "pattern": "^[a-z]{2}(-[A-Z]{2})?$"},
    "timezone": {"type": "string", "maxLength": 64},
    "paused": {"type": "boolean"},
    "required_facts": {"type": "array", "maxItems": 32, "uniqueItems": true, "items": {"$ref": "#/$defs/key"}},
    "facts": {"type": "object", "maxProperties": 64, "additionalProperties": false, "patternProperties": {"^[a-z][a-z0-9_]{0,40}$": {"type": "string", "maxLength": 300}}},
    "tools": {"type": "array", "maxItems": 64, "uniqueItems": true, "items": {"$ref": "#/$defs/tool"}},
    "profiles": {"type": "object", "minProperties": 1, "maxProperties": 8, "additionalProperties": false, "patternProperties": {"^[a-z][a-z0-9_-]{0,31}$": {"$ref": "#/$defs/profile"}}},
    "knowledge": {"type": "array", "maxItems": 32, "items": {"$ref": "#/$defs/path"}},
    "price_guard_sources": {"type": "array", "maxItems": 32, "items": {"$ref": "#/$defs/path"}},
    "handoff": {"type": "boolean"},
    "limits": {
      "type": "object", "additionalProperties": false,
      "properties": {
        "daily_usd": {"type": "number", "minimum": 0, "maximum": 1000},
        "monthly_usd": {"type": "number", "minimum": 0, "maximum": 10000},
        "per_minute": {"type": "integer", "minimum": 1, "maximum": 600},
        "burst": {"type": "integer", "minimum": 1, "maximum": 600},
        "max_model_calls": {"type": "integer", "minimum": 1, "maximum": 20},
        "max_output_tokens": {"type": "integer", "minimum": 16, "maximum": 8192},
        "idle_reset": {"type": "string", "pattern": "^[0-9]+(m|h)$"}
      }
    },
    "consent": {
      "type": "object", "additionalProperties": false, "required": ["enabled", "version"],
      "properties": {
        "enabled": {"type": "boolean"},
        "version": {"type": "string", "minLength": 1, "maxLength": 32},
        "notice": {"$ref": "#/$defs/path"},
        "accept": {"type": "array", "maxItems": 8, "items": {"type": "string", "minLength": 1, "maxLength": 32}}
      }
    },
    "media": {"$ref": "#/$defs/path"},
    "evals": {"$ref": "#/$defs/path"}
  },
  "$defs": {
    "key": {"type": "string", "pattern": "^[a-z][a-z0-9_]{0,40}$"},
    "tool": {"type": "string", "pattern": "^[a-z][a-z0-9_]{0,63}$"},
    "path": {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$"},
    "profile": {
      "type": "object", "additionalProperties": false, "required": ["persona", "rules", "tools"],
      "properties": {
        "public": {"type": "boolean"},
        "persona": {"$ref": "#/$defs/path"},
        "rules": {"$ref": "#/$defs/path"},
        "tools": {"type": "array", "maxItems": 64, "uniqueItems": true, "items": {"$ref": "#/$defs/tool"}},
        "collections": {"type": "array", "maxItems": 8, "items": {"$ref": "#/$defs/key"}}
      }
    }
  }
}`

var (
	schemaOnce     sync.Once
	schemaResolved *jsonschema.Resolved
	schemaErr      error
)

func resolvedSchema() (*jsonschema.Resolved, error) {
	schemaOnce.Do(func() {
		var s jsonschema.Schema
		if err := json.Unmarshal([]byte(templateSchemaJSON), &s); err != nil {
			schemaErr = fmt.Errorf("templates: embedded schema: %w", err)
			return
		}
		schemaResolved, schemaErr = s.Resolve(nil)
	})
	return schemaResolved, schemaErr
}

// validateSchema checks a decoded template.yaml document against the closed schema.
func validateSchema(doc any) error {
	rs, err := resolvedSchema()
	if err != nil {
		return err
	}
	// Round-trip through JSON so integers and maps have the types the validator expects.
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("template.yaml is not representable as JSON: %w", err)
	}
	var norm any
	if err := json.Unmarshal(raw, &norm); err != nil {
		return err
	}
	if err := rs.Validate(norm); err != nil {
		return fmt.Errorf("template.yaml violates the schema: %w", err)
	}
	return nil
}
