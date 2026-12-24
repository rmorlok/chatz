package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/invopop/jsonschema"
	validator "github.com/santhosh-tekuri/jsonschema/v6"
)

func (Value) JSONSchema() *jsonschema.Schema {
	r := jsonschema.Reflector{Anonymous: true, DoNotReference: true}
	env, path := r.Reflect(environment{}), r.Reflect(file{})
	env.Version, path.Version = "", ""
	return &jsonschema.Schema{OneOf: []*jsonschema.Schema{
		{Type: "string"}, env, path,
	}}
}

// Schema is used for both the checked-in editor schema and startup validation.
func Schema() ([]byte, error) {
	r := jsonschema.Reflector{Anonymous: true}
	s := r.Reflect(Settings{})
	s.Title = "Chatz service configuration"
	return json.MarshalIndent(s, "", "  ")
}

var compiledSchema = sync.OnceValues(func() (*validator.Schema, error) {
	data, err := Schema()
	if err != nil {
		return nil, err
	}
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	c := validator.NewCompiler()
	const uri = "https://chatz.local.test/config.schema.json"
	if err := c.AddResource(uri, doc); err != nil {
		return nil, err
	}
	return c.Compile(uri)
})

func validateShape(raw map[string]any) error {
	schema, err := compiledSchema()
	if err != nil {
		return fmt.Errorf("compile configuration schema: %w", err)
	}
	if err := schema.Validate(raw); err != nil {
		// Report the location, never the rejected value or raw error.
		var e *validator.ValidationError
		if errors.As(err, &e) {
			for len(e.Causes) > 0 {
				e = e.Causes[0]
			}
			if len(e.InstanceLocation) > 0 {
				return fmt.Errorf("invalid configuration at %s", strings.Join(e.InstanceLocation, "."))
			}
		}
		return errors.New("invalid configuration, check fields against config/schema.json")
	}
	return nil
}
