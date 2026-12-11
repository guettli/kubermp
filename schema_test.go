package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/invopop/jsonschema"
	validator "github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

const schemaFile = "kubermp.schema.json"

// TestSchema keeps kubermp.schema.json in sync with Config. Run
// go test -run TestSchema -update to rewrite it.
func TestSchema(t *testing.T) {
	t.Parallel()

	r := &jsonschema.Reflector{
		FieldNameTag:               "yaml",
		RequiredFromJSONSchemaTags: true, // nothing is required by omitempty
		DoNotReference:             false,
	}

	err := r.AddGoComments("github.com/guettli/kubermp", "./")
	if err != nil {
		t.Fatal(err)
	}

	s := r.Reflect(&Config{})
	s.ID = "https://raw.githubusercontent.com/guettli/kubermp/main/" + schemaFile
	s.Title = "kubermp.yaml"

	want, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		t.Fatal(err)
	}

	want = append(want, '\n')

	if *update {
		err := os.WriteFile(schemaFile, want, 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	got, err := os.ReadFile(schemaFile)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s is out of date, run go test -run TestSchema -update: %v", schemaFile, err)
	}
}

// The configs of the test project and of the README pass the schema, and a
// typo does not.
func TestSchema_Validates(t *testing.T) {
	t.Parallel()

	c := validator.NewCompiler()

	schema, err := validator.UnmarshalJSON(bytes.NewReader(mustRead(t, schemaFile)))
	if err != nil {
		t.Fatal(err)
	}

	err = c.AddResource(schemaFile, schema)
	if err != nil {
		t.Fatal(err)
	}

	sch, err := c.Compile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}

	readme := string(mustRead(t, "README.md"))
	start := strings.Index(readme, "```yaml\n# yaml-language-server")
	end := strings.Index(readme[start:], "\n```\n")

	for name, doc := range map[string]string{
		"testdata/project/kubermp.yaml": string(mustRead(t, "testdata/project/kubermp.yaml")),
		"README.md":                     readme[start+len("```yaml\n") : start+end],
	} {
		err := sch.Validate(yamlToJSON(t, doc))
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	err = sch.Validate(yamlToJSON(t, "clusters: {a: {components: {x: {manifest: [m]}}}}"))
	if err == nil {
		t.Error("typo manifest: no error")
	}
}

func mustRead(t *testing.T, name string) []byte {
	t.Helper()

	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

// yamlToJSON converts YAML to the value the validator expects.
func yamlToJSON(t *testing.T, doc string) any {
	t.Helper()

	var v any

	err := yaml.Unmarshal([]byte(doc), &v)
	if err != nil {
		t.Fatal(err)
	}

	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	out, err := validator.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	return out
}
