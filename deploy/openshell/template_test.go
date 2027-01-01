package openshell_test

import (
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// openShellTemplates are the OpenShell templates applied by the deploy
// pipeline. The deploy tool loads each file with yaml.safe_load and hands it
// to `oc process`, so each file must be exactly one OpenShift Template.
var openShellTemplates = []string{
	"openshell-gateway.yaml",
	"openshell-workspace.yaml",
	"openshell-credentials.yaml",
}

type openShellTemplate struct {
	Kind string `yaml:"kind"`

	Objects []struct {
		Kind     string `yaml:"kind"`
		Metadata struct {
			Name      string `yaml:"name"`
			Namespace string `yaml:"namespace"`
		} `yaml:"metadata"`
	} `yaml:"objects"`

	Parameters []struct {
		Name     string `yaml:"name"`
		Required bool   `yaml:"required"`
		Default  any    `yaml:"default"`
	} `yaml:"parameters"`
}

// TestOpenShellTemplatesSingleDocument verifies each file decodes as exactly
// one YAML document: the deploy tool's yaml.safe_load fails on a second
// document, so a stray "---" must never reappear in a rendered file.
func TestOpenShellTemplatesSingleDocument(t *testing.T) {
	for _, name := range openShellTemplates {
		t.Run(name, func(t *testing.T) {
			f, err := os.Open(name)
			if err != nil {
				t.Fatalf("failed to open %s: %v", name, err)
			}
			defer f.Close()

			dec := yaml.NewDecoder(f)
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				t.Fatalf("%s is not valid YAML: %v", name, err)
			}
			if doc == nil {
				t.Fatalf("%s is empty", name)
			}
			var extra map[string]any
			if err := dec.Decode(&extra); err != io.EOF {
				t.Fatalf("%s must contain exactly one YAML document (deploy tool uses yaml.safe_load)", name)
			}
		})
	}
}

// TestOpenShellTemplatesStructure verifies each file is an OpenShift Template
// whose objects all name a kind, and whose parameters are all required and
// carry no default: every value must come from the deployer, so an unset
// parameter fails `oc process` instead of silently deploying a placeholder.
func TestOpenShellTemplatesStructure(t *testing.T) {
	for _, name := range openShellTemplates {
		t.Run(name, func(t *testing.T) {
			var tmpl openShellTemplate
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatalf("failed to read %s: %v", name, err)
			}
			if err := yaml.Unmarshal(data, &tmpl); err != nil {
				t.Fatalf("%s is not valid YAML: %v", name, err)
			}

			if tmpl.Kind != "Template" {
				t.Errorf("expected kind=Template, got %q", tmpl.Kind)
			}
			if len(tmpl.Objects) == 0 {
				t.Errorf("%s declares no objects", name)
			}
			for _, obj := range tmpl.Objects {
				if obj.Kind == "" {
					t.Errorf("%s has an object without a kind", name)
				}
				if obj.Metadata.Name == "" {
					t.Errorf("%s has a %s object without a name", name, obj.Kind)
				}
			}
			if len(tmpl.Parameters) == 0 {
				t.Errorf("%s declares no parameters", name)
			}
			seen := map[string]bool{}
			for _, p := range tmpl.Parameters {
				if p.Name == "" {
					t.Errorf("%s has a parameter without a name", name)
					continue
				}
				if seen[p.Name] {
					t.Errorf("%s declares parameter %s twice", name, p.Name)
				}
				seen[p.Name] = true
				if !p.Required {
					t.Errorf("%s: parameter %s must be required", name, p.Name)
				}
				if p.Default != nil {
					t.Errorf("%s: parameter %s must not carry a default", name, p.Name)
				}
			}
		})
	}
}

// TestOpenShellTemplatesParametersMatchPlaceholders verifies that every
// ${...} placeholder in a file is declared in its parameters section and every
// declared parameter is used in the objects: an undeclared placeholder would
// pass through `oc process` unsubstituted, and an unused parameter would
// silently accept a value nothing consumes.
func TestOpenShellTemplatesParametersMatchPlaceholders(t *testing.T) {
	placeholderRe := regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*)\}`)
	// The parameters section itself contains no placeholders; only scan
	// the object entries, so a placeholder in a parameter default (which
	// must not exist anyway) cannot satisfy itself.
	for _, name := range openShellTemplates {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatalf("failed to read %s: %v", name, err)
			}
			var tmpl openShellTemplate
			if err := yaml.Unmarshal(data, &tmpl); err != nil {
				t.Fatalf("%s is not valid YAML: %v", name, err)
			}

			var declared []string
			for _, p := range tmpl.Parameters {
				declared = append(declared, p.Name)
			}

			// Objects section only: everything from the line
			// "objects:" up to the line "parameters:".
			text := string(data)
			objStart := strings.Index(text, "\nobjects:")
			paramStart := strings.Index(text, "\nparameters:")
			if objStart == -1 || paramStart == -1 || paramStart < objStart {
				t.Fatalf("%s does not have an objects section followed by parameters", name)
			}
			used := map[string]bool{}
			for _, m := range placeholderRe.FindAllStringSubmatch(text[objStart:paramStart], -1) {
				used[m[1]] = true
			}
			var usedList []string
			for u := range used {
				usedList = append(usedList, u)
			}
			sort.Strings(usedList)
			sort.Strings(declared)

			for _, p := range declared {
				if !used[p] {
					t.Errorf("%s declares parameter %s but no object uses it", name, p)
				}
			}
			for u := range used {
				found := false
				for _, p := range declared {
					if p == u {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("%s uses placeholder ${%s} but does not declare it as a parameter", name, u)
				}
			}
		})
	}
}
