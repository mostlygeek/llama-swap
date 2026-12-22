package config

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"gopkg.in/yaml.v3"
)

// TestConfig_ExampleMatchesSchema validates that docs/config.example.yaml
// conforms to docs/config-schema.json.
func TestConfig_ExampleMatchesSchema(t *testing.T) {
	const (
		schemaPath  = "../../docs/config-schema.json"
		examplePath = "../../docs/config.example.yaml"
	)

	schemaBytes, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("reading %s: %v", schemaPath, err)
	}

	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatalf("unmarshalling schema: %v", err)
	}

	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{
		BaseURI: "https://github.com/mostlygeek/llama-swap/",
	})
	if err != nil {
		t.Fatalf("resolving schema: %v", err)
	}

	exampleBytes, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatalf("reading %s: %v", examplePath, err)
	}

	// Convert YAML to a JSON-like value so numbers and keys match what the
	// validator expects.
	var yamlValue any
	if err := yaml.Unmarshal(exampleBytes, &yamlValue); err != nil {
		t.Fatalf("unmarshalling example yaml: %v", err)
	}
	jsonBytes, err := json.Marshal(yamlValue)
	if err != nil {
		t.Fatalf("converting example to json: %v", err)
	}
	var instance any
	if err := json.Unmarshal(jsonBytes, &instance); err != nil {
		t.Fatalf("unmarshalling example json: %v", err)
	}

	if err := resolved.Validate(instance); err != nil {
		t.Fatalf("config.example.yaml does not match config-schema.json:\n%v", err)
	}
}

// TestConfig_SchemaChecksMonitorSettings checks that config-schema.json
// validates a monitor's settings against the monitor named in `use`.
func TestConfig_SchemaChecksMonitorSettings(t *testing.T) {
	schemaBytes, err := os.ReadFile("../../docs/config-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://github.com/mostlygeek/llama-swap/"})
	if err != nil {
		t.Fatal(err)
	}

	validate := func(monitor string) error {
		var instance any
		if err := json.Unmarshal([]byte(`{"models":{},"performance":{"monitors":[`+monitor+`]}}`), &instance); err != nil {
			t.Fatal(err)
		}
		return resolved.Validate(instance)
	}

	for _, ok := range []string{
		`{"use":"sysmon"}`,
		`{"use":"sysmon","settings":null}`,
		`{"use":"lactd","settings":{"socket":"/run/lactd.sock","every":"30s"}}`,
		`{"use":"nvidia-smi","settings":{"path":"/usr/bin/nvidia-smi","disableIdlePause":true}}`,
		`{"use":"sysfs"}`,
		`{"use":"xpu-smi","settings":{"path":"/usr/bin/xpu-smi"}}`,
		`{"use":"dmon","settings":{"path":"/usr/bin/nvidia-smi","every":"10s","disableIdlePause":true}}`,
		`{"use":"testdata-smi","settings":{"gpus":4,"scenario":"split","omit":["gpu.fan"],"backfill":false}}`,
	} {
		if err := validate(ok); err != nil {
			t.Errorf("%s: unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{
		`{"use":"nope"}`,
		`{"settings":{}}`,
		`{"use":"sysmon","settings":{"path":"/x"}}`,
		`{"use":"lactd","settings":{"path":"/x"}}`,
		`{"use":"rocm-smi","extra":1}`,
		`{"use":"sysfs","settings":{"path":"/x"}}`,
		`{"use":"xpu-smi","settings":{"device":"x"}}`,
		`{"use":"dmon","settings":{"device":"x"}}`,
		`{"use":"testdata-smi","settings":{"scenario":"busy"}}`,
		`{"use":"testdata-smi","settings":{"gpus":17}}`,
	} {
		if err := validate(bad); err == nil {
			t.Errorf("%s: expected a schema error", bad)
		}
	}
}

// TestConfig_SchemaChecksAuthHooks checks that config-schema.json validates
// an auth hook's settings against the hook named in `use`, and refuses auth
// next to a non-empty apiKeys.
func TestConfig_SchemaChecksAuthHooks(t *testing.T) {
	schemaBytes, err := os.ReadFile("../../docs/config-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://github.com/mostlygeek/llama-swap/"})
	if err != nil {
		t.Fatal(err)
	}

	validate := func(doc string) error {
		var instance any
		if err := json.Unmarshal([]byte(`{"models":{},`+doc+`}`), &instance); err != nil {
			t.Fatal(err)
		}
		return resolved.Validate(instance)
	}

	for _, ok := range []string{
		`"auth":[{"use":"allow"}]`,
		`"auth":[{"use":"apiKeys","settings":{"keys":["k1","${env.KEY}"]}},{"use":"allow"}]`,
		`"auth":[{"use":"anonymous"}]`,
		`"auth":[{"use":"anonymous","settings":{"grants":[]}}]`,
		`"auth":[{"use":"anonymous","settings":{"grants":["inference",{"model":"small"}]}},{"use":"apiKeys","settings":{"keys":["k1"]}}]`,
		`"auth":[{"use":"apiKeys","settings":{"keys":["k1"]}}],"apiKeys":[]`,
		`"apiKeys":["k1"]`,
		`"auth":null`,
		`"auth":null,"apiKeys":["k1"]`,
		`"auth":[{"use":"authFile","settings":{"path":"/etc/llama-swap/auth.yaml"}},{"use":"apiKeys","settings":{"keys":["k1"]}}]`,
	} {
		if err := validate(ok); err != nil {
			t.Errorf("%s: unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{
		`"auth":[]`,
		`"auth":[{"use":"oauth"}]`,
		`"auth":[{"settings":{}}]`,
		`"auth":[{"use":"allow","settings":{"keys":["k1"]}}]`,
		`"auth":[{"use":"anonymous","settings":{"keys":["k1"]}}]`,
		`"auth":[{"use":"anonymous","settings":{"grants":["root"]}}]`,
		`"auth":[{"use":"apiKeys"}]`,
		`"auth":[{"use":"apiKeys","settings":{"keys":[]}}]`,
		`"auth":[{"use":"apiKeys","settings":{"keys":["a b"]}}]`,
		`"auth":[{"use":"keysFromFile","settings":{"path":"/x"}}]`,
		`"auth":[{"use":"apiKeys","settings":{"keys":["k"],"path":"/x"}}]`,
		`"auth":[{"use":"allow"}],"apiKeys":["k1"]`,
		`"auth":[{"use":"authFile"}]`,
		`"auth":[{"use":"authFile","settings":{}}]`,
		`"auth":[{"use":"authFile","settings":{"path":""}}]`,
		`"auth":[{"use":"authFile","settings":{"path":"/x","keys":["k"]}}]`,
	} {
		if err := validate(bad); err == nil {
			t.Errorf("%s: expected a validation error", bad)
		}
	}
}

// TestConfig_SchemaChecksGrantHooks checks that config-schema.json validates
// a grant hook's settings against the hook named in `use`.
func TestConfig_SchemaChecksGrantHooks(t *testing.T) {
	schemaBytes, err := os.ReadFile("../../docs/config-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://github.com/mostlygeek/llama-swap/"})
	if err != nil {
		t.Fatal(err)
	}
	validate := func(doc string) error {
		var instance any
		if err := json.Unmarshal([]byte(`{"models":{},"grants":[`+doc+`]}`), &instance); err != nil {
			t.Fatal(err)
		}
		return resolved.Validate(instance)
	}

	for _, ok := range []string{
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"]},"grants":["operator"]}`,
		`{"use":"keyName","settings":{"names":["ci-*"]},"grants":[{"allowHeaderFlag":"no-capture"}]}`,
		`{"use":"keyName","settings":{"names":["ci-*"]},"grants":["skipCapture"]}`,
		`{"use":"header","settings":{"name":"X-Team"},"grants":[{"model":"research/**"}]}`,
		`{"use":"header","settings":{"name":"X-Team","values":["a"]},"grants":["upstream"]}`,
		`{"use":"rules","settings":{"rules":[{"when":"keyName(a) | sourceIP(10.0.0.0/8)","grants":["inference"]}]}}`,
		`{"use":"rules","settings":{"rules":[{"when":"keyName(a)","grants":["inference"]}]},"grants":[]}`,
		`{"use":"tailcatNode","settings":{"nodes":["*","nodekey:abababababababababababababababababababababababababababababababab"]},"grants":["operator"]}`,
	} {
		if err := validate(ok); err != nil {
			t.Errorf("%s: unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{
		`{"use":"geoip","settings":{},"grants":["operator"]}`,
		`{"use":"sourceIP","grants":["operator"]}`,
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"]}}`,
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"],"grants":["operator"]}}`,
		`{"use":"sourceIP","settings":{"cidrs":[]},"grants":["operator"]}`,
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"]},"grants":["root"]}`,
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"]},"grants":[]}`,
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"],"names":["a"]},"grants":["operator"]}`,
		`{"use":"keyName","settings":{"names":["a"]},"grants":[{"allowHeaderFlag":"No-Capture"}]}`,
		`{"use":"keyName","settings":{"names":["a"]},"grants":[{"model":"a","allowHeaderFlag":"b"}]}`,
		`{"use":"header","settings":{},"grants":["operator"]}`,
		`{"use":"tailcatNode","settings":{"nodes":[]},"grants":["operator"]}`,
		`{"use":"tailcatNode","settings":{"nodes":["nodekey:AB"]},"grants":["operator"]}`,
		`{"use":"tailcatNode","settings":{"nodes":["*"]}}`,
		`{"use":"rules","settings":{"rules":[]}}`,
		`{"use":"rules","settings":{"rules":[{"when":"keyName(a)"}]}}`,
		`{"use":"rules","settings":{"rules":[{"when":"","grants":["operator"]}]}}`,
		`{"use":"rules","settings":{"rules":[{"when":"keyName(a)","grants":["inference"]}]},"grants":["operator"]}`,
	} {
		if err := validate(bad); err == nil {
			t.Errorf("%s: expected a validation error", bad)
		}
	}
}
