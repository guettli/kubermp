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

	want := generateSchema(t)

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

// generateSchema returns the schema of Config.
func generateSchema(t *testing.T) []byte {
	t.Helper()

	r := &jsonschema.Reflector{
		FieldNameTag:               "yaml",
		RequiredFromJSONSchemaTags: true, // nothing is required by omitempty
	}

	err := r.AddGoComments("github.com/guettli/kubermp", "./")
	if err != nil {
		t.Fatal(err)
	}

	s := r.Reflect(&Config{})
	s.ID = "https://raw.githubusercontent.com/guettli/kubermp/main/" + schemaFile
	s.Title = "kubermp config"

	refine(s)

	want, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		t.Fatal(err)
	}

	return append(want, '\n')
}

// refine adds what the Go types cannot express, and makes the
// descriptions read well in editors.
func refine(s *jsonschema.Schema) {
	names := &jsonschema.Schema{Pattern: nameRegex.String()}
	def := s.Definitions

	// `app:` without a value uses the top-level component as it is.
	clusterComponents := def["Cluster"].Properties.Value("components")
	clusterComponents.AdditionalProperties = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{
		{Ref: "#/$defs/Component"}, {Type: "null"},
	}}
	clusterComponents.PropertyNames = names
	clusterComponents.MinProperties = new(uint64(1))

	clusters := def["Config"].Properties.Value("clusters")
	clusters.PropertyNames = names
	clusters.MinProperties = new(uint64(1))

	def["Config"].Properties.Value("components").PropertyNames = names
	def["HelmSource"].Properties.Value("repo").Pattern = "^(https?|oci)://"
	def["HelmSource"].Properties.Value("version").Pattern = versionRegex.String()

	// One paragraph per description: editors show a line break of the Go
	// comment as a new paragraph.
	for _, d := range def {
		d.Description = strings.Join(strings.Fields(d.Description), " ")

		for pair := d.Properties.Oldest(); pair != nil; pair = pair.Next() {
			pair.Value.Description = strings.Join(strings.Fields(pair.Value.Description), " ")
		}
	}
}

// The configs of the test project and of the README pass the schema, and a
// typo does not.
func TestSchema_Validates(t *testing.T) {
	t.Parallel()

	c := validator.NewCompiler()

	schema, err := validator.UnmarshalJSON(bytes.NewReader(generateSchema(t)))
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
	if start < 0 {
		t.Fatal("README.md: no yaml example with the schema comment")
	}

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

	for _, bad := range []string{
		"clusters: {a: {components: {x: {manifest: [m]}}}}",                                   // typo
		"clusters: {A: {components: {x: {manifests: [m]}}}}",                                  // name
		"clusters: {a: {components: {}}}",                                                     // empty
		"clusters: {a: {components: {x: {command: []}}}}",                                     // empty command
		"clusters: {a: {components: {x: {helm: {repo: ftp://r, chart: c, version: 1.0.0}}}}}", // scheme
		"clusters: {a: {components: {x: {helm: {repo: oci://r, chart: c, version: ^1.0}}}}}",  // range
	} {
		if sch.Validate(yamlToJSON(t, bad)) == nil {
			t.Errorf("%s: no error", bad)
		}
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
