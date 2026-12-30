package costnative

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type part struct {
	Label Nullable[string] `json:"label,omitzero"`
}

type partialUpdate struct {
	Name  *string                     `json:"name,omitempty"`
	Note  Nullable[string]            `json:"note,omitzero"`
	Tags  Nullable[[]string]          `json:"tags,omitzero"`
	Extra Nullable[map[string]string] `json:"extra,omitzero"`
	Part  Nullable[part]              `json:"part,omitzero"`
	IDs   *[]string                   `json:"ids,omitempty"`
}

func TestAFieldOfAnUpdateIsLeftOutNullOrAValue(t *testing.T) {
	for name, tc := range map[string]struct {
		update partialUpdate
		want   string
	}{
		"nothing is sent for a field left alone": {partialUpdate{}, `{}`},
		"null empties":                           {partialUpdate{Note: Null[string]()}, `{"note":null}`},
		"a value sets":                           {partialUpdate{Note: Value("n")}, `{"note":"n"}`},
		"an empty value is a value":              {partialUpdate{Note: Value("")}, `{"note":""}`},
		"an empty list is not null":              {partialUpdate{Tags: Value([]string{})}, `{"tags":[]}`},
		"nor is a nil one":                       {partialUpdate{Tags: Value[[]string](nil)}, `{"tags":[]}`},
		"nor is a nil map":                       {partialUpdate{Extra: Value[map[string]string](nil)}, `{"extra":{}}`},
		"a list can be null":                     {partialUpdate{Tags: Null[[]string]()}, `{"tags":null}`},
		"an object keeps the rule inside":        {partialUpdate{Part: Value(part{Label: Null[string]()})}, `{"part":{"label":null}}`},
		"a pointer to an empty list is sent":     {partialUpdate{IDs: &[]string{}}, `{"ids":[]}`},
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(tc.update)
			if err != nil || string(raw) != tc.want {
				t.Fatalf("sent %s, %v; want %s", raw, err, tc.want)
			}
			var read partialUpdate
			if err := json.Unmarshal(raw, &read); err != nil {
				t.Fatal(err)
			}
			if again, _ := json.Marshal(read); string(again) != tc.want {
				t.Errorf("read back as %s, want %s", again, tc.want)
			}
		})
	}
}

func TestNullableSaysWhichOfTheThreeItIs(t *testing.T) {
	var absent Nullable[int]
	for name, tc := range map[string]struct {
		field        Nullable[int]
		zero, isNull bool
		value        int
		ok           bool
	}{
		"absent": {absent, true, false, 0, false},
		"null":   {Null[int](), false, true, 0, false},
		"value":  {Value(0), false, false, 0, true},
	} {
		value, ok := tc.field.Get()
		if tc.field.IsZero() != tc.zero || tc.field.IsNull() != tc.isNull || value != tc.value || ok != tc.ok {
			t.Errorf("%s: %+v", name, tc.field)
		}
	}
	if err := json.Unmarshal([]byte(`"x"`), &absent); err == nil {
		t.Error("read a string as an int")
	}
}

// What the document says of each field a PATCH merges is what its type can say: null where null
// empties it, only left out where null is refused, and in an object within the same again.
func TestEveryPatchSendsNullExactlyWhereItEmpties(t *testing.T) {
	c := loadContract(t)
	fields := map[bool]int{}
	for _, op := range c.operations() {
		if op.method != "PATCH" {
			continue
		}
		m, ok := method(newTestClient(t, "key"), op.id)
		if !ok {
			t.Errorf("no method for %s", op.id)
			continue
		}
		body := m.Type().In(m.Type().NumIn() - 2)
		c.checkMerge(t, op.id, at(op.bodyContent(), "application/json", "schema").(node), body, fields)
	}
	if fields[true] < 50 || fields[false] < 50 {
		t.Fatalf("checked %d fields null empties and %d it does not", fields[true], fields[false])
	}
}

func (c contract) checkMerge(t *testing.T, where string, source node, typ reflect.Type, fields map[bool]int) {
	t.Helper()
	schema, name, _ := c.schema(source)
	required := list(schema["required"])
	if raw := again(t, typ, `{}`); len(required) == 0 && raw != `{}` {
		t.Errorf("%s: an update that changes nothing sends %s", where, raw)
	}
	for key, property := range schema["properties"].(node) {
		inner, innerName, nullable := c.schema(property.(node))
		if slices.Contains(required, any(key)) {
			continue
		}
		fields[nullable]++
		want := `{}`
		if nullable {
			want = fmt.Sprintf(`{%q:null}`, key)
		}
		if got := again(t, typ, fmt.Sprintf(`{%q:null}`, key)); got != want {
			t.Errorf("%s: %s.%s set to null sends %s, want %s", where, name, key, got, want)
		}
		field, ok := typ.FieldByNameFunc(func(field string) bool { return strings.EqualFold(field, key) })
		if ok && inner["properties"] != nil && innerName != name && !c.takenWhole(innerName) {
			c.checkMerge(t, where, property.(node), held(field.Type), fields)
		}
	}
}

// again reads raw into the type and writes it again.
func again(t *testing.T, typ reflect.Type, raw string) string {
	t.Helper()
	value := reflect.New(typ)
	if err := json.Unmarshal([]byte(raw), value.Interface()); err != nil {
		t.Fatalf("%s does not hold %s: %v", typ, raw, err)
	}
	written, err := json.Marshal(value.Interface())
	if err != nil {
		t.Fatal(err)
	}
	return string(written)
}

// held is the type a pointer or a Nullable holds.
func held(typ reflect.Type) reflect.Type {
	if typ.Kind() == reflect.Pointer {
		return typ.Elem()
	}
	if value, ok := typ.FieldByName("value"); ok {
		return value.Type
	}
	return typ
}

// takenWhole reports whether another request than a PATCH takes the object too: there a field left out
// is its default, so the object is a value that replaces, not one that merges.
func (c contract) takenWhole(name string) bool {
	seen := map[string]bool{}
	var visit func(n any)
	visit = func(n any) {
		switch v := n.(type) {
		case []any:
			for _, inner := range v {
				visit(inner)
			}
		case node:
			if ref, ok := v["$ref"].(string); ok && !seen[ref] {
				seen[ref] = true
				visit(at(c.root, "components", "schemas", strings.TrimPrefix(ref, "#/components/schemas/")))
			}
			for _, inner := range v {
				visit(inner)
			}
		}
	}
	for _, op := range c.operations() {
		if op.method != "PATCH" {
			visit(op.bodyContent())
		}
	}
	return seen["#/components/schemas/"+name]
}
