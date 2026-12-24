package tools

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/eddiectc/aharness/model"
)

type schemaDoc struct {
	Type       string                     `json:"type"`
	Properties map[string]json.RawMessage `json:"properties"`
	Required   []string                   `json:"required"`
}

func TestSchemasMatchArgumentStructs(t *testing.T) {
	schemas := make(map[string]schemaDoc)
	for _, s := range Schemas() {
		var doc schemaDoc
		if err := jsonv2.Unmarshal(s.Parameters, &doc); err != nil {
			t.Fatalf("unmarshal %s schema: %v", s.Name, err)
		}
		schemas[s.Name] = doc
	}

	tests := []struct {
		name   string
		args   any
		sample string
	}{
		{
			name:   "read_file",
			args:   readFileArgs{},
			sample: `{"intent":"read a","path":"a.txt","offset":2,"limit":10}`,
		},
		{
			name:   "read_image",
			args:   readImageArgs{},
			sample: `{"intent":"look at the screenshot","path":"shot.png"}`,
		},
		{
			name:   "generate_image",
			args:   generateImageArgs{},
			sample: `{"intent":"make a logo","prompt":"a red square logo","path":"art/logo.png","references":["art/ref.png"],"size":"1024x1024","count":2}`,
		},
		{
			name:   "generate_model",
			args:   generateModelArgs{},
			sample: `{"intent":"make a crate","prompt":"a wooden crate","path":"art/crate.glb","references":["art/ref.png"]}`,
		},
		{
			name:   "edit_file",
			args:   editFileArgs{},
			sample: `{"intent":"edit a","path":"a.txt","old_string":"a","new_string":"b","replace_all":true}`,
		},
		{
			name:   "search",
			args:   searchArgs{},
			sample: `{"intent":"search a","pattern":"x","path":".","glob":"*.go","case_sensitive":true,"max_results":5}`,
		},
		{
			name:   "run_command",
			args:   runCommandArgs{},
			sample: `{"intent":"run tests","command":"true","cwd":".","timeout_ms":1000}`,
		},
		{
			name:   "web_search",
			args:   webSearchArgs{},
			sample: `{"intent":"search the web","query":"aharness","max_results":5,"categories":"general","language":"en","time_range":"day"}`,
		},
		{
			name:   "web_fetch",
			args:   webFetchArgs{},
			sample: `{"intent":"fetch a page","url":"https://example.com/","offset":0}`,
		},
		{
			name:   "todo",
			args:   todoArgs{},
			sample: `{"intent":"plan the work","items":[{"content":"read the docs","status":"pending"},{"content":"write the tool","status":"in_progress"}]}`,
		},
		{
			name:   "delegate",
			args:   DelegateArgs{},
			sample: `{"intent":"delegate the search","tasks":[{"agent":"explore","task":"find the projection","session":""}]}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc, ok := schemas[tc.name]
			if !ok {
				t.Fatalf("schema %q is missing", tc.name)
			}
			if doc.Type != "object" {
				t.Errorf("schema type = %q, want object", doc.Type)
			}
			fields := jsonFieldNames(reflect.TypeOf(tc.args))
			for name := range doc.Properties {
				if !fields[name] {
					t.Errorf("schema property %q has no argument-struct field", name)
				}
			}
			for name := range fields {
				if _, ok := doc.Properties[name]; !ok {
					t.Errorf("argument-struct field %q is missing from the schema", name)
				}
			}
			for _, required := range doc.Required {
				if _, ok := doc.Properties[required]; !ok {
					t.Errorf("required name %q is not a schema property", required)
				}
				if !fields[required] {
					t.Errorf("required name %q has no argument-struct field", required)
				}
			}

			target := reflect.New(reflect.TypeOf(tc.args)).Interface()
			if err := jsonv2.Unmarshal([]byte(tc.sample), target, jsonv2.RejectUnknownMembers(true)); err != nil {
				t.Errorf("schema sample does not decode into %s args: %v", tc.name, err)
			}
			target = reflect.New(reflect.TypeOf(tc.args)).Interface()
			if err := jsonv2.Unmarshal([]byte(`{"unknown_member":true}`), target, jsonv2.RejectUnknownMembers(true)); err == nil {
				t.Errorf("%s args accepted an unknown member with RejectUnknownMembers(true)", tc.name)
			}
		})
	}
}

func TestSchemaRequiredFields(t *testing.T) {
	want := map[string][]string{
		"read_file":      {"intent", "path"},
		"edit_file":      {"intent", "path", "old_string", "new_string"},
		"search":         {"intent", "pattern"},
		"run_command":    {"intent", "command"},
		"web_search":     {"intent", "query"},
		"web_fetch":      {"intent", "url"},
		"todo":           {"intent"},
		"delegate":       {"intent", "tasks"},
		"read_image":     {"intent", "path"},
		"generate_image": {"intent", "prompt", "path"},
		"generate_model": {"intent", "path"},
	}
	for _, s := range Schemas() {
		var doc schemaDoc
		if err := jsonv2.Unmarshal(s.Parameters, &doc); err != nil {
			t.Fatalf("unmarshal %s schema: %v", s.Name, err)
		}
		got := strings.Join(doc.Required, ",")
		if want := strings.Join(want[s.Name], ","); got != want {
			t.Errorf("%s required = %q, want %q", s.Name, got, want)
		}
	}
}

func TestEveryCurrentToolDeclaresAnIntent(t *testing.T) {
	for _, s := range Schemas() {
		var doc schemaDoc
		if err := jsonv2.Unmarshal(s.Parameters, &doc); err != nil {
			t.Fatalf("unmarshal %s schema: %v", s.Name, err)
		}
		raw, ok := doc.Properties["intent"]
		if !ok {
			t.Errorf("%s schema does not declare intent", s.Name)
			continue
		}
		var property struct {
			Type      string `json:"type"`
			MaxLength int    `json:"maxLength"`
		}
		if err := jsonv2.Unmarshal(raw, &property); err != nil {
			t.Errorf("%s intent property: %v", s.Name, err)
		}
		if property.Type != "string" || property.MaxLength != MaxIntentBytes {
			t.Errorf("%s intent = %+v, want a string capped at %d", s.Name, property, MaxIntentBytes)
		}
		if !slices.Contains(doc.Required, "intent") {
			t.Errorf("%s schema does not require intent", s.Name)
		}
	}

	// toolset-v0 is frozen prompt material and predates the shared argument.
	for _, s := range SchemasForMust(t, "toolset-v0") {
		if strings.Contains(string(s.Parameters), `"intent"`) {
			t.Errorf("frozen toolset-v0 %s declares intent", s.Name)
		}
	}
}

func TestNamesMatchesSchemas(t *testing.T) {
	schemas := Schemas()
	names := Names()

	if len(names) != len(schemas) {
		t.Fatalf("Names() length = %d, Schemas() length = %d", len(names), len(schemas))
	}
	for i, schema := range schemas {
		if names[i] != schema.Name {
			t.Errorf("Names()[%d] = %q, Schemas()[%d].Name = %q", i, names[i], i, schema.Name)
		}
	}
	for i, name := range names {
		if name == "" {
			t.Errorf("Names()[%d] is empty; a version bump left a stale range", i)
		}
	}
	// The current set must name every tool it declares, read_image included.
	if !slices.Contains(names, NameReadImage) {
		t.Errorf("Names() omits %q: %v", NameReadImage, names)
	}
	if !slices.Contains(names, NameDelegate) {
		t.Errorf("Names() omits %q: %v", NameDelegate, names)
	}
	if !slices.Contains(names, NameGenerateImage) {
		t.Errorf("Names() omits %q: %v", NameGenerateImage, names)
	}
	if !slices.Contains(names, NameGenerateModel) {
		t.Errorf("Names() omits %q: %v", NameGenerateModel, names)
	}
	// Names is the name form of Schemas, not of a frozen set.
	if got, want := names, NamesWithout(); !slices.Equal(got, want) {
		t.Errorf("Names() = %v, NamesWithout() = %v", got, want)
	}
}

func TestNamesForVersionAndExclusions(t *testing.T) {
	for _, version := range []string{"toolset-v0", "toolset-v1", Version} {
		got, err := NamesFor(version)
		if err != nil {
			t.Fatalf("NamesFor(%q): %v", version, err)
		}
		schemas, err := SchemasFor(version)
		if err != nil {
			t.Fatalf("SchemasFor(%q): %v", version, err)
		}
		want := make([]string, len(schemas))
		for i, schema := range schemas {
			want[i] = schema.Name
		}
		if !slices.Equal(got, want) {
			t.Fatalf("NamesFor(%q) = %v, want %v", version, got, want)
		}
	}
	got, err := NamesFor(Version, NameDelegate, NameTodo)
	if err != nil {
		t.Fatalf("NamesFor exclusions: %v", err)
	}
	for _, name := range got {
		if name == NameDelegate || name == NameTodo {
			t.Fatalf("exclusion kept %q in %v", name, got)
		}
	}
	if _, err := NamesFor("toolset-future"); err == nil {
		t.Fatal("NamesFor accepted an unknown version")
	}
	without, err := NamesFor(Version, NameDelegate)
	if err != nil {
		t.Fatalf("NamesFor: %v", err)
	}
	if !slices.Equal(NamesWithout(NameDelegate), without) {
		t.Fatalf("NamesWithout = %v, NamesFor = %v", NamesWithout(NameDelegate), without)
	}
	if NameReadFile == "" || NameDelegate != "delegate" || NameRunCommand != "run_command" {
		t.Fatal("stable tool-name constants changed")
	}
}

func TestSchemasForToolsetVersions(t *testing.T) {
	if Version != "toolset-v6" {
		t.Fatalf("Version = %q, want toolset-v6", Version)
	}
	if !SupportsVersion("toolset-v0") || !SupportsVersion("toolset-v1") || !SupportsVersion("toolset-v2") || !SupportsVersion("toolset-v3") || !SupportsVersion("toolset-v4") || !SupportsVersion("toolset-v5") {
		t.Errorf("SupportsVersion rejects a replayable version")
	}
	if SupportsVersion("toolset-v9") || SupportsVersion("") {
		t.Errorf("SupportsVersion accepts an unknown version")
	}
	if _, err := SchemasFor("toolset-v9"); err == nil {
		t.Errorf("SchemasFor(unknown) error = nil, want error")
	}

	v0, err := SchemasFor("toolset-v0")
	if err != nil {
		t.Fatalf("SchemasFor(toolset-v0): %v", err)
	}
	v1, err := SchemasFor("toolset-v1")
	if err != nil {
		t.Fatalf("SchemasFor(toolset-v1): %v", err)
	}
	v2, err := SchemasFor("toolset-v2")
	if err != nil {
		t.Fatalf("SchemasFor(toolset-v2): %v", err)
	}
	v3, err := SchemasFor("toolset-v3")
	if err != nil {
		t.Fatalf("SchemasFor(toolset-v3): %v", err)
	}
	v4, err := SchemasFor("toolset-v4")
	if err != nil {
		t.Fatalf("SchemasFor(toolset-v4): %v", err)
	}
	v5, err := SchemasFor("toolset-v5")
	if err != nil {
		t.Fatalf("SchemasFor(toolset-v5): %v", err)
	}
	v6, err := SchemasFor(Version)
	if err != nil {
		t.Fatalf("SchemasFor(%s): %v", Version, err)
	}
	if got := Schemas(); !reflect.DeepEqual(got, v6) {
		t.Errorf("Schemas() does not return the current set")
	}
	if got, want := names(v2), names(v1)+",delegate"; got != want {
		t.Errorf("toolset-v2 names = %q, want %q", got, want)
	}
	if got, want := names(v3), names(v2)+",read_image"; got != want {
		t.Errorf("toolset-v3 names = %q, want %q", got, want)
	}
	if got, want := names(v4), names(v3)+",generate_image"; got != want {
		t.Errorf("toolset-v4 names = %q, want %q", got, want)
	}
	if got, want := names(v5), names(v4)+",generate_model"; got != want {
		t.Errorf("toolset-v5 names = %q, want %q", got, want)
	}
	if got, want := names(v6), names(v5); got != want {
		t.Errorf("toolset-v6 names = %q, want the v5 tool set %q", got, want)
	}
	if _, ok := schemaByName(v2, "read_image"); ok {
		t.Errorf("toolset-v2 declares read_image; the frozen set must not grow")
	}
	if _, ok := schemaByName(v3, "generate_image"); ok {
		t.Errorf("toolset-v3 declares generate_image; the frozen set must not grow")
	}
	if _, ok := schemaByName(v4, "generate_model"); ok {
		t.Errorf("toolset-v4 declares generate_model; the frozen set must not grow")
	}
	v4Generate := findSchema(t, v4, NameGenerateImage)
	for _, want := range []string{"read_image", "untrusted data"} {
		if !strings.Contains(v4Generate.Description, want) {
			t.Errorf("toolset-v4 generate_image description missing %q: %q", want, v4Generate.Description)
		}
	}
	for _, want := range []string{`"maxItems": 4`, `"maximum": 4`, `"required": ["intent", "prompt", "path"]`} {
		if !strings.Contains(string(v4Generate.Parameters), want) {
			t.Errorf("toolset-v4 generate_image parameters missing %s", want)
		}
	}
	v5Model := findSchema(t, v5, NameGenerateModel)
	for _, want := range []string{"static", "GLB", "unrigged", "untrusted data"} {
		if !strings.Contains(v5Model.Description, want) {
			t.Errorf("toolset-v5 generate_model description missing %q: %q", want, v5Model.Description)
		}
	}
	for _, want := range []string{`"maxItems": 4`, `"maxLength": 8192`, `"required": ["intent", "path"]`} {
		if !strings.Contains(string(v5Model.Parameters), want) {
			t.Errorf("toolset-v5 generate_model parameters missing %s", want)
		}
	}
	// toolset-v5 stays frozen at the four-task delegate declaration.
	v5Delegate := findSchema(t, v5, NameDelegate)
	if !strings.Contains(v5Delegate.Description, "up to four child agents") {
		t.Errorf("toolset-v5 delegate description changed: %q", v5Delegate.Description)
	}
	if !strings.Contains(string(v5Delegate.Parameters), `"maxItems": 4`) {
		t.Errorf("toolset-v5 delegate parameters changed: %s", v5Delegate.Parameters)
	}
	// toolset-v6 changes only the delegate declaration; every other schema is
	// byte-identical to v5.
	v6Delegate := findSchema(t, v6, NameDelegate)
	if !strings.Contains(v6Delegate.Description, "up to eight child agents") {
		t.Errorf("toolset-v6 delegate description = %q, want up to eight child agents", v6Delegate.Description)
	}
	if !strings.Contains(string(v6Delegate.Parameters), `"maxItems": 8`) {
		t.Errorf("toolset-v6 delegate parameters missing maxItems 8: %s", v6Delegate.Parameters)
	}
	if len(v6) != len(v5) {
		t.Fatalf("toolset-v6 schemas = %d, want %d", len(v6), len(v5))
	}
	for i, schema := range v5 {
		if schema.Name == NameDelegate {
			continue
		}
		if !reflect.DeepEqual(schema, v6[i]) {
			t.Errorf("toolset-v6 %s differs from the frozen toolset-v5 declaration", schema.Name)
		}
	}
	if got, want := names(v0), "read_file,edit_file,search,run_command"; got != want {
		t.Errorf("toolset-v0 names = %q, want the frozen %q", got, want)
	}
	v1Names := strings.Split(names(v1), ",")
	for _, want := range []string{"read_file", "edit_file", "search", "run_command", "web_search", "web_fetch", "todo"} {
		if !slices.Contains(v1Names, want) {
			t.Errorf("toolset-v1 is missing %q: %v", want, v1Names)
		}
	}

	v0Read := findSchema(t, v0, "read_file")
	v1Read := findSchema(t, v1, "read_file")
	if !strings.Contains(v0Read.Description, "defaults to 100") ||
		!strings.Contains(string(v0Read.Parameters), `"default": 100`) ||
		!strings.Contains(string(v0Read.Parameters), `"maximum": 500`) {
		t.Errorf("toolset-v0 read_file is not the frozen 100/500 declaration")
	}
	for _, want := range []string{"defaults to 2000", "capped at 4000", "60 KiB", "continue with offset=N"} {
		if !strings.Contains(v1Read.Description, want) {
			t.Errorf("toolset-v1 read_file description missing %q: %q", want, v1Read.Description)
		}
	}
	for _, want := range []string{`"default": 2000`, `"maximum": 4000`} {
		if !strings.Contains(string(v1Read.Parameters), want) {
			t.Errorf("toolset-v1 read_file parameters missing %s", want)
		}
	}

	v1Search := findSchema(t, v1, "search")
	if !strings.Contains(v1Search.Description, "**") || !strings.Contains(v1Search.Description, "60 KiB") {
		t.Errorf("toolset-v1 search description missing ** or the 60 KiB cap")
	}
	if !strings.Contains(string(v1Search.Parameters), "** matches") {
		t.Errorf("toolset-v1 search glob parameter does not document **")
	}
	v1Command := findSchema(t, v1, "run_command")
	if !strings.Contains(v1Command.Description, "64 KiB") {
		t.Errorf("toolset-v1 run_command description missing the inline cap")
	}
	v1WebSearch := findSchema(t, v1, "web_search")
	if !strings.Contains(v1WebSearch.Description, "untrusted data") {
		t.Errorf("toolset-v1 web_search description missing the untrusted-data warning")
	}
	if !strings.Contains(string(v1WebSearch.Parameters), `"maximum": 10`) {
		t.Errorf("toolset-v1 web_search parameters missing the result cap")
	}
	v1WebFetch := findSchema(t, v1, "web_fetch")
	if !strings.Contains(v1WebFetch.Description, "untrusted data") {
		t.Errorf("toolset-v1 web_fetch description missing the untrusted-data warning")
	}
	if !strings.Contains(string(v1WebFetch.Parameters), `"required": ["intent", "url"]`) {
		t.Errorf("toolset-v1 web_fetch parameters missing the required url")
	}
	if strings.Contains(string(v1WebFetch.Parameters), "userinfo") {
		t.Errorf("toolset-v1 web_fetch schema documents provider-only fields")
	}
	v1Todo := findSchema(t, v1, "todo")
	for _, want := range []string{"replace the whole list", "omit items", "in_progress"} {
		if !strings.Contains(v1Todo.Description, want) {
			t.Errorf("toolset-v1 todo description missing %q: %q", want, v1Todo.Description)
		}
	}
	for _, want := range []string{`"maxItems": 50`, `"required": ["intent"]`, `"enum": ["pending", "in_progress", "completed"]`} {
		if !strings.Contains(string(v1Todo.Parameters), want) {
			t.Errorf("toolset-v1 todo parameters missing %s", want)
		}
	}

	v0[0].Name = "mutated"
	if SchemasForMust(t, "toolset-v0")[0].Name != "read_file" {
		t.Errorf("SchemasFor shares its backing slice with callers")
	}
	v1[0].Name = "mutated"
	if Schemas()[0].Name != "read_file" {
		t.Errorf("Schemas shares its backing slice with callers")
	}
}

// TestDelegateSchemaCapMatchesRegistryLimit keeps the schema maxItems and the
// execution limit from drifting apart for every version that declares
// delegate.
func TestDelegateSchemaCapMatchesRegistryLimit(t *testing.T) {
	for _, version := range []string{"toolset-v2", "toolset-v3", "toolset-v4", "toolset-v5", Version} {
		t.Run(version, func(t *testing.T) {
			schema := findSchema(t, SchemasForMust(t, version), NameDelegate)
			var doc struct {
				Properties map[string]struct {
					MaxItems int `json:"maxItems"`
				} `json:"properties"`
			}
			if err := jsonv2.Unmarshal(schema.Parameters, &doc); err != nil {
				t.Fatalf("unmarshal delegate schema: %v", err)
			}
			if got, want := doc.Properties["tasks"].MaxItems, delegateTaskLimit(version); got != want {
				t.Fatalf("%s delegate maxItems = %d, task limit = %d", version, got, want)
			}
		})
	}
	if got := delegateTaskLimit(""); got != maxDelegateTasks {
		t.Fatalf("delegateTaskLimit(\"\") = %d, want the current cap %d", got, maxDelegateTasks)
	}
	if got := delegateTaskLimit("toolset-v9"); got != legacyMaxDelegateTasks {
		t.Fatalf("delegateTaskLimit(unknown) = %d, want the smaller legacy cap %d", got, legacyMaxDelegateTasks)
	}
}

func TestRegistrySchemasFollowToolsetVersion(t *testing.T) {
	registry, _ := newTestRegistry(t)
	registry.SetToolsetVersion("toolset-v5")
	got := registry.Schemas()
	want := SchemasForMust(t, "toolset-v5")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SetToolsetVersion(toolset-v5) Schemas() does not match SchemasFor")
	}
	delegate := findSchema(t, got, NameDelegate)
	if !strings.Contains(string(delegate.Parameters), `"maxItems": 4`) {
		t.Fatalf("toolset-v5 registry delegate schema lacks maxItems 4: %s", delegate.Parameters)
	}
	registry.SetToolsetVersion("")
	if !reflect.DeepEqual(registry.Schemas(), Schemas()) {
		t.Fatal("clearing the version did not restore the current toolset")
	}
	registry.SetToolsetVersion("toolset-v9")
	if !reflect.DeepEqual(registry.Schemas(), Schemas()) {
		t.Fatal("unknown version did not fall back to the current toolset")
	}
}

func SchemasForMust(t *testing.T, version string) []model.ToolSchema {
	t.Helper()
	schemas, err := SchemasFor(version)
	if err != nil {
		t.Fatalf("SchemasFor(%q): %v", version, err)
	}
	return schemas
}

func findSchema(t *testing.T, schemas []model.ToolSchema, name string) model.ToolSchema {
	t.Helper()
	for _, schema := range schemas {
		if schema.Name == name {
			return schema
		}
	}
	t.Fatalf("schema %q is missing", name)
	return model.ToolSchema{}
}

func schemaByName(schemas []model.ToolSchema, name string) (model.ToolSchema, bool) {
	for _, schema := range schemas {
		if schema.Name == name {
			return schema, true
		}
	}
	return model.ToolSchema{}, false
}

func names(schemas []model.ToolSchema) string {
	out := make([]string, 0, len(schemas))
	for _, schema := range schemas {
		out = append(out, schema.Name)
	}
	return strings.Join(out, ",")
}

func jsonFieldNames(t reflect.Type) map[string]bool {
	out := make(map[string]bool, t.NumField())
	for i := range t.NumField() {
		tag := t.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name != "" {
			out[name] = true
		}
	}
	return out
}
